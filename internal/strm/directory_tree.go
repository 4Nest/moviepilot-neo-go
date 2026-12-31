package strm

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// GenerateModeDirectoryTree 是「目录树同步」模式：用 115 官方 export_dir
// 一次性导出整棵目录树后直接写 .strm，不再逐目录 ListDir。
const GenerateModeDirectoryTree GenerateMode = "directory_tree"

// CloudTreeLister 通过 115 官方「导出目录树」接口返回指定根下的全部文件条目。
// 与 CloudDirLister 的逐目录列举不同，它一次返回整棵树（已由 L4 按 cloud_file_cache 补全元数据）。
type CloudTreeLister func(ctx context.Context, storageSlug, cid, cloudRoot string) ([]CloudEntry, error)

// ResolveExportDirTreeRelPath 把 115 export_dir 导出的一条路径解析成相对 cloudRoot 的路径。
// matched=false 表示无法归属到该根（调用方应计入异常）；
// matched=true 且 rel=="" 表示该条目是根目录自身或其祖先目录节点，应直接跳过（不是异常）。
func ResolveExportDirTreeRelPath(raw, cloudRoot string) (rel string, matched bool) {
	cleanRaw := path.Clean(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
	if cleanRaw == "" || cleanRaw == "." || cleanRaw == "/" {
		return "", true
	}
	root := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudRoot), "/"))
	if root == "/" || root == "." {
		return strings.Trim(cleanRaw, "/"), true
	}
	rootTrim := strings.Trim(root, "/")
	rawTrim := strings.Trim(cleanRaw, "/")
	if rawTrim == rootTrim {
		return "", true
	}
	if strings.HasPrefix(rawTrim, rootTrim+"/") {
		return safeExportDirRel(strings.TrimPrefix(rawTrim, rootTrim+"/"))
	}
	rs := strings.Split(rawTrim, "/")
	cs := strings.Split(rootTrim, "/")
	rootName := cs[len(cs)-1]
	for i, seg := range rs {
		if seg != rootName {
			continue
		}
		if i == len(rs)-1 {
			return "", true
		}
		return safeExportDirRel(strings.Join(rs[i+1:], "/"))
	}
	// 导出树可能从 cloudRoot 的祖先开始（例如「已整理」「已整理/动画电影」），这些节点应跳过而不是算异常。
	if isExportDirAncestorSegments(rs, cs) {
		return "", true
	}
	return "", false
}

func safeExportDirRel(rel string) (string, bool) {
	clean := path.Clean(rel)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || strings.ContainsRune(clean, 0) {
		return "", false
	}
	return clean, true
}

func isExportDirAncestorSegments(raw, root []string) bool {
	if len(raw) == 0 || len(raw) >= len(root) {
		return false
	}
	for start := 0; start+len(raw) <= len(root); start++ {
		ok := true
		for i := range raw {
			if raw[i] != root[start+i] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// exportTreePathHasHiddenSegment 判断目录树条目相对 cloudRoot 的路径中是否包含以 "." 开头的隐藏段。
func exportTreePathHasHiddenSegment(fullPath, cloudRoot string) bool {
	rel, ok := ResolveExportDirTreeRelPath(fullPath, cloudRoot)
	if !ok || rel == "" {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

// SetTreeLister 注入目录树导出器（nil 时 directory_tree 模式报错，不影响原三种模式）。
func (g *Generator) SetTreeLister(fn CloudTreeLister) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.treeLister = fn
	g.mu.Unlock()
}

// SetTreeCapability 注入按存储判断当前是否具备目录树导出能力的回调。
// 例如 115 需要健康 Cookie、光鸭需要授权；能力不满足时 incremental/overwrite/sync_clean 继续走 ListDir，避免事中失败后无法回退。
func (g *Generator) SetTreeCapability(fn func(storageSlug string) bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.treeCapable = fn
	g.mu.Unlock()
}

// useTreeListerForMappings 判断本轮映射是否可走 115/光鸭目录树导出（treeLister 已注入且全部启用映射都是支持导出的存储）。
func (g *Generator) useTreeListerForMappings(mappings []SyncMapping) bool {
	if g == nil {
		return false
	}
	g.mu.RLock()
	hasTree := g.treeLister != nil
	capable := g.treeCapable
	g.mu.RUnlock()
	if !hasTree {
		return false
	}
	enabled := 0
	for _, m := range mappings {
		if !m.Enabled {
			continue
		}
		slug := normSyncSlug(m.StorageSlug)
		if slug != "u115" && slug != domain.CloudSlugGuangya {
			return false
		}
		if capable != nil && !capable(slug) {
			return false
		}
		enabled++
	}
	return enabled > 0
}

// runDirectoryTree 执行一次目录树同步：逐 mapping 导出整棵树 -> 过滤 -> WriteAtomic。
// 默认只补新增/变更、保留未变 mtime；cleanOrphans=true 时复用同一棵导出树做 sync_clean 孤儿清理（受 delete_fuse 与共享 strmRoot 保护，导出/写盘有错误则不清理）。
func (g *Generator) runDirectoryTree(ctx context.Context, req GenerateRequest, filter *compiledStrmFilter, writeMode GenerateMode, cleanOrphans bool) error {
	g.mu.RLock()
	treeLister := g.treeLister
	g.mu.RUnlock()
	if treeLister == nil {
		return fmt.Errorf("STRM 目录树导出器未初始化")
	}
	proj := g.writer.Projector()
	deleteFuse, _ := NormalizeStrmDeleteFuseConfig(req.DeleteFuse)
	aggByRoot := make(map[string]*strmRootCleanAgg)
	var orderedRoots []string
	existingByPath := g.loadExistingStrmRecords(ctx, req.Mappings)
	firstErrSet := false
	var firstErr error
	registerRootError := func(cleanRoot string, m SyncMapping) {
		if cleanRoot == "" || cleanRoot == "." || cleanRoot == "/" {
			return
		}
		agg := aggByRoot[cleanRoot]
		if agg == nil {
			agg = &strmRootCleanAgg{root: cleanRoot, generated: make(map[string]bool)}
			aggByRoot[cleanRoot] = agg
			orderedRoots = append(orderedRoots, cleanRoot)
		}
		agg.mappings = append(agg.mappings, m)
		agg.hadErrors = true
	}
	for _, m := range req.Mappings {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !m.Enabled {
			g.mu.Lock()
			g.status.MappingsDone++
			g.mu.Unlock()
			continue
		}
		mapCtx := ctx
		if server := strings.TrimSpace(m.EmbyServer); server != "" {
			mapCtx = WithRefreshServer(ctx, server)
		}
		slug := strings.TrimSpace(m.StorageSlug)
		if slug == "" {
			slug = "u115"
		}
		cloudRoot := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(m.CloudDir), "/"))
		strmRoot := strings.TrimSpace(m.StrmDir)
		if strmRoot == "" {
			strmRoot = proj.StrmRoot
		}
		cleanRoot, rootErr := g.writer.ValidateTargetDir(strmRoot)
		if rootErr != nil {
			g.recordError(rootErr)
			if !firstErrSet {
				firstErr, firstErrSet = rootErr, true
			}
			g.mu.Lock()
			g.status.MappingsDone++
			g.mu.Unlock()
			continue
		}
		strmRoot = cleanRoot
		g.mu.Lock()
		g.status.CurrentDir = cloudRoot
		g.mu.Unlock()
		if IsStagingCloudPath(cloudRoot, req.StagingPrefixes) {
			g.mu.Lock()
			g.status.SkippedStaging++
			g.mu.Unlock()
			g.mu.Lock()
			g.status.MappingsDone++
			g.mu.Unlock()
			continue
		}
		cid := "0"
		if cloudRoot != "/" && g.resolver != nil {
			var rerr error
			cid, rerr = g.resolver(mapCtx, slug, cloudRoot)
			if rerr != nil {
				if !firstErrSet {
					firstErr, firstErrSet = rerr, true
				}
				g.recordError(fmt.Errorf("解析云端目录失败(%s): %w", cloudRoot, rerr))
				registerRootError(cleanRoot, m)
				g.mu.Lock()
				g.status.MappingsDone++
				g.mu.Unlock()
				continue
			}
		}
		mappingHadErrors := false
		entries, err := treeLister(mapCtx, slug, cid, cloudRoot)
		if err != nil {
			g.recordError(err)
			if !firstErrSet {
				firstErr, firstErrSet = err, true
			}
			mappingHadErrors = true
			// 树导出可能部分成功（返回了条目同时附带错误），有结果时仍继续写入已确认的条目，但本轮禁止孤儿清理。
		}
		g.mu.Lock()
		g.status.ScannedDirs++
		g.mu.Unlock()
		workers := req.NumThreads
		if workers < 1 {
			workers = 1
		}
		sem := make(chan struct{}, workers)
		var wg sync.WaitGroup
		var errMu sync.Mutex
		var genMu sync.Mutex
		generated := make(map[string]bool, len(entries))
		for _, ch := range entries {
			if ctx.Err() != nil {
				wg.Wait()
				return ctx.Err()
			}
			if ch.IsDir {
				continue
			}
			g.mu.Lock()
			g.status.ScannedFiles++
			g.mu.Unlock()
			if exportTreePathHasHiddenSegment(ch.Path, cloudRoot) {
				continue
			}
			if IsStagingCloudPath(ch.Path, req.StagingPrefixes) {
				g.mu.Lock()
				g.status.SkippedStaging++
				g.mu.Unlock()
				continue
			}
			up := strings.ToUpper(strings.ReplaceAll(ch.Path, "\\", "/"))
			if strings.Contains(up, "/BDMV/") {
				g.mu.Lock()
				g.status.SkippedBDMV++
				g.mu.Unlock()
				continue
			}
			if !IsSupportedStrmVideoExt(path.Base(ch.Name)) {
				continue
			}
			if filter != nil && !filter.allow(ch.Name, ch.Path, ch.Size) {
				g.mu.Lock()
				g.status.SkippedFiltered++
				g.mu.Unlock()
				continue
			}
			wg.Add(1)
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				wg.Done()
				wg.Wait()
				return ctx.Err()
			}
			go func(ch CloudEntry) {
				defer wg.Done()
				defer func() { <-sem }()
				outPath, _, _, _, _, werr := g.writeEntryStrmBatched(mapCtx, slug, ch, cloudRoot, strmRoot, proj, writeMode, "", false, false, existingByPath)
				if werr != nil {
					g.recordError(werr)
					errMu.Lock()
					mappingHadErrors = true
					if !firstErrSet {
						firstErr, firstErrSet = werr, true
					}
					errMu.Unlock()
					return
				}
				if strings.TrimSpace(outPath) != "" {
					genMu.Lock()
					generated[filepath.Clean(outPath)] = true
					genMu.Unlock()
				}
			}(ch)
		}
		wg.Wait()
		if cleanRoot := filepath.Clean(strings.TrimSpace(strmRoot)); cleanRoot != "" && cleanRoot != "." && cleanRoot != "/" {
			agg := aggByRoot[cleanRoot]
			if agg == nil {
				agg = &strmRootCleanAgg{root: cleanRoot, generated: make(map[string]bool)}
				aggByRoot[cleanRoot] = agg
				orderedRoots = append(orderedRoots, cleanRoot)
			}
			agg.mappings = append(agg.mappings, m)
			for p := range generated {
				agg.generated[p] = true
			}
			if mappingHadErrors {
				agg.hadErrors = true
			}
		}
		g.mu.Lock()
		g.status.MappingsDone++
		g.mu.Unlock()
	}
	if cleanOrphans && ctx.Err() == nil && len(orderedRoots) > 0 {
		if cerr := g.cleanupOrphanedStrms(ctx, req, aggByRoot, orderedRoots, deleteFuse); cerr != nil && !firstErrSet {
			firstErr, firstErrSet = cerr, true
		}
	}
	if firstErr != nil {
		g.mu.RLock()
		errCount := g.status.Errors
		g.mu.RUnlock()
		return fmt.Errorf("STRM 目录树生成存在 %d 个错误（最近错误: %v）", errCount, firstErr)
	}
	return nil
}
