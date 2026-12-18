package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

const (
	directoryMonitorStateConfigKey      = "DirectoryMonitorProcessedState"
	directoryMonitorDefaultStableWindow = 30 * time.Second
	maxDirectoryMonitorStateEntries     = 20000
)

type directoryMonitorFileFingerprint struct {
	Path          string `json:"path,omitempty"`
	Size          int64  `json:"size"`
	MtimeUnixNano int64  `json:"mtime_unix_nano"`
	ProcessedAt   int64  `json:"processed_at"`
}

type directoryMonitorOptions struct {
	NowFn        func() time.Time
	StableWindow time.Duration
	OnOutcome    func(scheduler.JobOutcome)
}

type overlappingMonitorRoot struct {
	DownloadPath string
	LibraryRoot  string
}

type directoryMonitorScanPlan struct {
	ScanRoots            []string
	ExcludedLibraryRoots map[string]struct{}
	SkippedOverlaps      []overlappingMonitorRoot
}

var (
	directoryMonitorInFlightMu sync.Mutex
	directoryMonitorInFlight   = make(map[string]struct{})
	directoryMonitorStateMu    sync.Mutex
)

func acquireDirectoryMonitorInFlight(key string) bool {
	directoryMonitorInFlightMu.Lock()
	defer directoryMonitorInFlightMu.Unlock()
	if _, exists := directoryMonitorInFlight[key]; exists {
		return false
	}
	directoryMonitorInFlight[key] = struct{}{}
	return true
}

func releaseDirectoryMonitorInFlight(key string) {
	directoryMonitorInFlightMu.Lock()
	defer directoryMonitorInFlightMu.Unlock()
	delete(directoryMonitorInFlight, key)
}

func mutateDirectoryMonitorState(
	ctx context.Context,
	database *db.DB,
	fn func(state map[string]directoryMonitorFileFingerprint) bool,
) error {
	if database == nil || fn == nil {
		return nil
	}
	directoryMonitorStateMu.Lock()
	defer directoryMonitorStateMu.Unlock()
	state := loadDirectoryMonitorState(ctx, database)
	if !fn(state) {
		return nil
	}
	trimDirectoryMonitorState(state, maxDirectoryMonitorStateEntries)
	return saveDirectoryMonitorState(ctx, database, state)
}

func runDirectoryMonitorJob(ctx context.Context, deps transferJobDeps, report scheduler.ProgressReporter) error {
	return runDirectoryMonitorWithOptions(ctx, deps, report, directoryMonitorOptions{})
}

func runDirectoryMonitorWithOptions(
	ctx context.Context,
	deps transferJobDeps,
	report scheduler.ProgressReporter,
	opts directoryMonitorOptions,
) error {
	emitOutcome := func(out scheduler.JobOutcome) {
		scheduler.SetJobOutcome(ctx, out)
		if opts.OnOutcome != nil {
			opts.OnOutcome(out)
		}
	}

	if deps.TransferChain == nil || deps.DB == nil {
		emitOutcome(scheduler.JobOutcome{
			Changed: false,
			Summary: "整理链路或数据库未就绪，跳过目录监控整理",
		})
		if report != nil {
			report(100, "目录监控整理完成", nil)
		}
		return nil
	}

	nowFn := opts.NowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	stableWindow := opts.StableWindow
	if stableWindow <= 0 {
		stableWindow = directoryMonitorDefaultStableWindow
	}

	// 动态刷新本地媒体库根目录
	localRoot := resolveLocalLibraryRoot(ctx, deps.DB, deps.DefaultMediaRoot)
	curProj := deps.TransferChain.Projector()
	if localRoot != "" && localRoot != curProj.LocalRoot {
		curProj.LocalRoot = localRoot
		deps.TransferChain.SetProjector(curProj)
	}

	plan := collectDirectoryMonitorScanPlan(ctx, deps.DB, localRoot)
	for _, ov := range plan.SkippedOverlaps {
		if deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "跳过与媒体库目录重叠的监控根目录，防止自循环",
				"download_path", ov.DownloadPath,
				"library_root", ov.LibraryRoot,
			)
		}
	}
	if len(plan.ScanRoots) == 0 {
		emitOutcome(scheduler.JobOutcome{
			Changed: false,
			Summary: "未配置启用的本地目录监控规则，跳过扫描",
		})
		if report != nil {
			report(100, "目录监控整理完成", nil)
		}
		return nil
	}

	// 在全局状态锁内读取当前已处理快照用于本轮筛选，后续写回全部走 mutateDirectoryMonitorState 增量合并
	directoryMonitorStateMu.Lock()
	initialState := loadDirectoryMonitorState(ctx, deps.DB)
	directoryMonitorStateMu.Unlock()

	type candidateFile struct {
		path     string
		scanRoot string
		stateKey string
		size     int64
		mtime    int64
		hadState bool
	}
	var (
		candidates         []candidateFile
		candidateIdxByKey  = make(map[string]int)
		existingRoots      []string
		unstableSkipped    int
		untrackedCandPaths []string
	)

	for _, scanRoot := range plan.ScanRoots {
		if err := ctx.Err(); err != nil {
			return err
		}
		rootInfo, err := os.Stat(scanRoot)
		if err != nil || !rootInfo.IsDir() {
			if deps.Logger != nil {
				deps.Logger.DebugContext(ctx, "目录监控根目录不可用，跳过本次扫描", "dir", scanRoot)
			}
			continue
		}
		existingRoots = append(existingRoots, scanRoot)

		walkErr := filepath.WalkDir(scanRoot, func(path string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			cleanPath := filepath.Clean(path)
			name := d.Name()

			if d.IsDir() {
				if cleanPath != scanRoot {
					if isIgnoredMonitorDirName(name) {
						return filepath.SkipDir
					}
					if _, isLib := plan.ExcludedLibraryRoots[cleanPath]; isLib {
						return filepath.SkipDir
					}
					if canonDir := canonicalMonitorPath(cleanPath); canonDir != "" {
						if _, isLib := plan.ExcludedLibraryRoots[canonDir]; isLib {
							return filepath.SkipDir
						}
					}
				}
				return nil
			}

			if isIncompleteOrHiddenMonitorFile(name) || !isSupportedVideoFile(cleanPath) {
				return nil
			}
			info, serr := os.Stat(cleanPath)
			if serr != nil || info.IsDir() || info.Size() <= 0 {
				return nil
			}

			if nowFn().Sub(info.ModTime()) < stableWindow {
				unstableSkipped++
				return nil
			}

			stateKey := db.NormalizeTransferSrcKey(cleanPath)
			mtimeNano := info.ModTime().UnixNano()
			fp, exists := initialState[stateKey]
			if exists && fp.Size == info.Size() && fp.MtimeUnixNano == mtimeNano {
				return nil
			}

			if prevIdx, dup := candidateIdxByKey[stateKey]; dup {
				// 嵌套 download_path 时同轮去重，并优先保留更长前缀（更具体）的 scanRoot
				if len(scanRoot) > len(candidates[prevIdx].scanRoot) {
					candidates[prevIdx].scanRoot = scanRoot
				}
				return nil
			}

			candidateIdxByKey[stateKey] = len(candidates)
			candidates = append(candidates, candidateFile{
				path:     cleanPath,
				scanRoot: scanRoot,
				stateKey: stateKey,
				size:     info.Size(),
				mtime:    mtimeNano,
				hadState: exists,
			})
			if !exists {
				untrackedCandPaths = append(untrackedCandPaths, cleanPath)
			}
			return nil
		})
		if walkErr != nil && !errors.Is(walkErr, context.Canceled) && !errors.Is(walkErr, context.DeadlineExceeded) && deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "遍历目录监控路径异常", "dir", scanRoot, "error", walkErr.Error())
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	// 自动裁剪已不存在的旧记录（锁内读取最新状态并仅删确认不存在的条目，防止覆盖其他并发写入）
	if len(existingRoots) > 0 && len(initialState) > 0 {
		_ = mutateDirectoryMonitorState(ctx, deps.DB, func(latest map[string]directoryMonitorFileFingerprint) bool {
			return pruneDirectoryMonitorState(latest, existingRoots)
		})
	}

	// 平滑兼容已有 transferhistory 成功记录：仅对首次进入状态表（!hadState）的候选文件查库补录指纹并跳过，
	// 若已有指纹但文件被覆盖更新（hadState=true 且 size/mtime 改变）则正常触发重整。
	if len(untrackedCandPaths) > 0 {
		if succeededSrcs, herr := deps.DB.FindSucceededTransferSrcs(ctx, untrackedCandPaths); herr == nil && len(succeededSrcs) > 0 {
			backfill := make(map[string]directoryMonitorFileFingerprint)
			filtered := make([]candidateFile, 0, len(candidates))
			nowUnix := nowFn().Unix()
			for _, cand := range candidates {
				if !cand.hadState && succeededSrcs[cand.stateKey] {
					backfill[cand.stateKey] = directoryMonitorFileFingerprint{
						Path:          cand.path,
						Size:          cand.size,
						MtimeUnixNano: cand.mtime,
						ProcessedAt:   nowUnix,
					}
					continue
				}
				filtered = append(filtered, cand)
			}
			candidates = filtered
			if len(backfill) > 0 {
				_ = mutateDirectoryMonitorState(ctx, deps.DB, func(latest map[string]directoryMonitorFileFingerprint) bool {
					changed := false
					for k, fp := range backfill {
						if _, ok := latest[k]; !ok {
							latest[k] = fp
							changed = true
						}
					}
					return changed
				})
			}
		} else if herr != nil && deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "目录监控查询历史成功记录失败，将按常规流程检查", "error", herr.Error())
		}
	}

	if len(candidates) == 0 {
		summary := "目录监控 0 变更"
		if unstableSkipped > 0 {
			summary = fmt.Sprintf("目录监控暂跳过 %d 个写入未稳定文件", unstableSkipped)
		}
		emitOutcome(scheduler.JobOutcome{
			Changed: false,
			Summary: summary,
			Metrics: map[string]any{"count": 0, "unstable": unstableSkipped},
		})
		if report != nil {
			report(100, summary, nil)
		}
		return nil
	}

	var (
		transferredFiles int
		queuedFiles      int
		failedFiles      int
		guardDeferred    int
	)
	usedBatchRelPaths := make(map[string]int, len(candidates))
	usedBatchCompanions := make(map[string]bool, len(candidates)*2)

	var endBatchScope func()
	if len(candidates) > 1 {
		endBatchScope = deps.TransferChain.BeginBatchScope()
	}
	defer func() {
		if endBatchScope != nil {
			endBatchScope()
		}
	}()

	newProcessedFPs := make(map[string]directoryMonitorFileFingerprint)

	for idx, cand := range candidates {
		if err := ctx.Err(); err != nil {
			break
		}
		if deps.TransferChain.HasActiveSrcPath(cand.path) {
			continue
		}
		if !acquireDirectoryMonitorInFlight(cand.stateKey) {
			continue
		}

		func() {
			defer releaseDirectoryMonitorInFlight(cand.stateKey)

			// 持锁快速复查最新持久状态，避免并发轮次或异步回调刚落盘指纹后重复整理
			directoryMonitorStateMu.Lock()
			latestMap := loadDirectoryMonitorState(ctx, deps.DB)
			latestFP, existsNow := latestMap[cand.stateKey]
			directoryMonitorStateMu.Unlock()
			if existsNow && latestFP.Size == cand.size && latestFP.MtimeUnixNano == cand.mtime {
				return
			}

			dirChain := buildDirChainForFile(cand.path, cand.scanRoot)
			var (
				parsed *domain.ParsedMedia
				media  *domain.MediaInfo
			)
			if deps.MediaChain != nil {
				parsed, media, _ = deps.MediaChain.Recognize(ctx, filepath.Base(cand.path), "", dirChain, true)
			} else if deps.Recognizer != nil {
				parsed, _ = deps.Recognizer.Parse(ctx, filepath.Base(cand.path), "", dirChain, true)
			}
			if parsed == nil {
				parsed = metainfo.ParsePath(cand.path)
			}
			if parsed == nil {
				failedFiles++
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "目录监控无法解析视频文件名，跳过", "file", filepath.Base(cand.path))
				}
				return
			}

			if media == nil {
				media = buildFallbackMediaInfo(parsed, nil, nil, 0, "")
			} else {
				if strings.TrimSpace(media.Title) == "" {
					media.Title = strings.TrimSpace(parsed.Title)
				}
				if media.Type == "" || media.Type == domain.MediaTypeUnknown {
					media.Type = parsed.Type
				}
				if media.Year == "" {
					media.Year = parsed.Year
				}
			}

			season := 0
			if parsed.BeginSeason != nil {
				season = *parsed.BeginSeason
			}
			episodes := extractEpisodesFromParsed(parsed)
			if media.Type == domain.MediaTypeMovie && len(episodes) == 0 {
				episodes = []int{0}
			}
			if season > 0 && parsed.BeginSeason == nil {
				sn := season
				parsed.BeginSeason = &sn
			}

			mediaCat := ""
			if media != nil {
				mediaCat = strings.TrimSpace(media.Category)
				if mediaCat == "" && deps.CategoryMatcher != nil {
					mediaCat = strings.TrimSpace(deps.CategoryMatcher.MatchMediaInfo(media))
				}
			}

			dirRule := resolveDirectoryRuleForMediaSource(ctx, deps.DB, cand.path, media.Type, mediaCat, localRoot)
			relPath, rerr := buildStandardMediaRelPathWithFlags(ctx, deps.DB, deps.CategoryMatcher, parsed, media, cand.path, dirRule.HasFolderFlags, dirRule.UseTypeFolder, dirRule.UseCatFolder, deps.RenameHooks)
			if rerr != nil {
				failedFiles++
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "目录监控渲染标准整理路径失败，跳过文件", "file", filepath.Base(cand.path), "error", rerr.Error())
				}
				return
			}
			relPath = ensureUniqueBatchRelPath(relPath, usedBatchRelPaths, cand.path, cand.scanRoot)
			companions := chain.CollectLocalCompanionFiles(cand.path, cand.scanRoot, relPath.Base(), usedBatchCompanions)

			if strings.EqualFold(strings.TrimSpace(dirRule.DestStorage), "u115") {
				if cooling, until, reason := checkTransferCloudGuard(deps); cooling {
					guardDeferred++
					if deps.Logger != nil {
						deps.Logger.InfoContext(ctx, fmt.Sprintf("115 风控冷却中（预计 %s 恢复），暂缓目录监控整理：%s", until.Format("15:04:05"), filepath.Base(cand.path)),
							"file", filepath.Base(cand.path),
							"reason", reason,
						)
					}
					return
				}
			}

			targetSlug := normalizeCloudStorageSlug(dirRule.DestStorage)
			if !isCloudStorageLabel(targetSlug) {
				targetSlug = "u115"
			}

			candCopy := cand
			out, terr := deps.TransferChain.Execute(ctx, chain.TransferTask{
				SrcStorage:     "local",
				SrcPath:        cand.path,
				DestStorage:    dirRule.DestStorage,
				DestRoot:       dirRule.DestRoot,
				StorageSlug:    targetSlug,
				MediaRelPath:   relPath,
				Mode:           dirRule.Mode,
				DeleteSource:   dirRule.DeleteSource,
				SourceRoot:     dirRule.SourceRoot,
				OverwriteMode:  dirRule.OverwriteMode,
				CompanionFiles: companions,
				Media:          media,
				Parsed:         parsed,
				Season:         season,
				Episodes:       episodes,
				FileSize:       cand.size,
				TransferSource: "organize",
				AsyncUpload:    true,
				OnAsyncComplete: func(cbCtx context.Context, asyncOut *chain.TransferOutcome, asyncErr error) {
					if asyncErr == nil && asyncOut != nil && asyncOut.Status && deps.DB != nil {
						_ = mutateDirectoryMonitorState(cbCtx, deps.DB, func(latest map[string]directoryMonitorFileFingerprint) bool {
							latest[candCopy.stateKey] = directoryMonitorFileFingerprint{
								Path:          candCopy.path,
								Size:          candCopy.size,
								MtimeUnixNano: candCopy.mtime,
								ProcessedAt:   nowFn().Unix(),
							}
							return true
						})
					}
				},
			})
			if terr != nil {
				failedFiles++
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "目录监控整理文件失败", "file", filepath.Base(cand.path), "error", terr.Error())
				}
				return
			}
			if out != nil && out.Queued {
				if !out.Deduplicated {
					queuedFiles++
				}
				return
			}
			if out != nil && out.Status {
				transferredFiles++
				newProcessedFPs[cand.stateKey] = directoryMonitorFileFingerprint{
					Path:          cand.path,
					Size:          cand.size,
					MtimeUnixNano: cand.mtime,
					ProcessedAt:   nowFn().Unix(),
				}
			}
		}()

		if report != nil && len(candidates) > 0 {
			report(float64(idx+1)*100/float64(len(candidates)), fmt.Sprintf("目录监控整理中（已入库 %d 个文件）", transferredFiles), nil)
		}
	}

	if len(newProcessedFPs) > 0 {
		_ = mutateDirectoryMonitorState(context.WithoutCancel(ctx), deps.DB, func(latest map[string]directoryMonitorFileFingerprint) bool {
			for k, fp := range newProcessedFPs {
				latest[k] = fp
			}
			return true
		})
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if deps.EventBus != nil && transferredFiles > 0 {
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_ = deps.EventBus.WaitIdle(waitCtx)
		cancel()
	}

	var summaryParts []string
	if transferredFiles > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("入库 %d 个文件", transferredFiles))
	}
	if queuedFiles > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("排队上传 %d 个文件", queuedFiles))
	}
	if unstableSkipped > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("跳过未稳定 %d 个", unstableSkipped))
	}
	if guardDeferred > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("风控暂缓 %d 个", guardDeferred))
	}
	if failedFiles > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("失败 %d 个", failedFiles))
	}
	summary := "目录监控 0 变更"
	if len(summaryParts) > 0 {
		summary = "目录监控：" + strings.Join(summaryParts, "，")
	}

	emitOutcome(scheduler.JobOutcome{
		Changed: transferredFiles > 0 || queuedFiles > 0,
		Summary: summary,
		Metrics: map[string]any{
			"count":    transferredFiles,
			"queued":   queuedFiles,
			"unstable": unstableSkipped,
			"deferred": guardDeferred,
			"failed":   failedFiles,
		},
	})
	if report != nil {
		report(100, summary, nil)
	}
	return nil
}

func canonicalMonitorPath(raw string) string {
	clean := filepath.Clean(strings.TrimSpace(raw))
	if clean == "" || clean == "." {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	return clean
}

func isSameOrSubPath(target, root string) bool {
	if target == "" || root == "" {
		return false
	}
	if target == root {
		return true
	}
	if root == "/" {
		return strings.HasPrefix(target, "/")
	}
	return strings.HasPrefix(target, root+string(filepath.Separator))
}

func addExcludedLibraryRoot(dst map[string]struct{}, raw string) {
	cleanRoot := filepath.Clean(strings.TrimSpace(raw))
	if cleanRoot == "" || cleanRoot == "." {
		return
	}
	dst[cleanRoot] = struct{}{}
	if canon := canonicalMonitorPath(cleanRoot); canon != "" {
		dst[canon] = struct{}{}
	}
}

func collectDirectoryMonitorScanPlan(ctx context.Context, database *db.DB, localRoot string) directoryMonitorScanPlan {
	plan := directoryMonitorScanPlan{
		ExcludedLibraryRoots: make(map[string]struct{}),
	}
	if localRoot != "" {
		addExcludedLibraryRoot(plan.ExcludedLibraryRoots, localRoot)
	}
	if database == nil {
		return plan
	}
	raw, ok, err := database.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return plan
	}
	arr, ok := raw.([]any)
	if !ok {
		return plan
	}

	seenScan := make(map[string]struct{})
	var rawScanRoots []string
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if en, exists := m["enabled"]; exists {
			if b, isB := en.(bool); isB && !b {
				continue
			}
		}

		// 收集所有启用规则的本地 library_path 用于防自循环排除
		destStorage := strings.ToLower(strings.TrimSpace(firstMapString(m, "library_storage", "dir_dest_storage")))
		if destStorage == "" || destStorage == "local" {
			if libRaw := strings.TrimSpace(firstMapString(m, "library_path", "dir_dest_path")); libRaw != "" {
				addExcludedLibraryRoot(plan.ExcludedLibraryRoots, libRaw)
			}
		}

		// 仅本地存储且 monitor_type 为 monitor / all 的规则才纳入目录监控扫描
		srcStorage := strings.ToLower(strings.TrimSpace(firstMapString(m, "storage")))
		if srcStorage != "" && srcStorage != "local" {
			continue
		}
		if !domain.IsDirectoryMonitorScanEnabled(firstMapString(m, "monitor_type")) {
			continue
		}

		dlRaw := strings.TrimSpace(firstMapString(m, "download_path", "dir_src_path"))
		if dlRaw == "" {
			continue
		}
		cleanDL := filepath.Clean(dlRaw)
		if cleanDL == "" || cleanDL == "." {
			continue
		}
		if _, dup := seenScan[cleanDL]; dup {
			continue
		}
		seenScan[cleanDL] = struct{}{}
		rawScanRoots = append(rawScanRoots, cleanDL)
	}

	// 过滤掉与任一 ExcludedLibraryRoots 重叠（相等或位于其子树内，含 symlink 规范路径比对）的 scanRoot，阻断自循环
	for _, scanRoot := range rawScanRoots {
		canonScan := canonicalMonitorPath(scanRoot)
		overlappedLib := ""
		for libRoot := range plan.ExcludedLibraryRoots {
			if isSameOrSubPath(scanRoot, libRoot) || isSameOrSubPath(canonScan, libRoot) {
				overlappedLib = libRoot
				break
			}
		}
		if overlappedLib != "" {
			plan.SkippedOverlaps = append(plan.SkippedOverlaps, overlappingMonitorRoot{
				DownloadPath: scanRoot,
				LibraryRoot:  overlappedLib,
			})
			continue
		}
		plan.ScanRoots = append(plan.ScanRoots, scanRoot)
	}
	return plan
}

func isIgnoredMonitorDirName(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(name))
	switch lower {
	case "@eadir", "#recycle", "#snapshot", "lost+found", "synoindex_media", "system volume information":
		return true
	default:
		return false
	}
}

func isIncompleteOrHiddenMonitorFile(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, suffix := range []string{
		".part",
		".!qb",
		".tmp",
		".crdownload",
		".downloading",
		".aria2",
		".temp",
		".bc!",
		".utpart",
	} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func loadDirectoryMonitorState(ctx context.Context, database *db.DB) map[string]directoryMonitorFileFingerprint {
	out := make(map[string]directoryMonitorFileFingerprint)
	if database == nil {
		return out
	}
	raw, ok, err := database.GetConfigRaw(ctx, directoryMonitorStateConfigKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return make(map[string]directoryMonitorFileFingerprint)
	}
	return out
}

func saveDirectoryMonitorState(ctx context.Context, database *db.DB, state map[string]directoryMonitorFileFingerprint) error {
	if database == nil {
		return nil
	}
	return database.SetConfig(ctx, directoryMonitorStateConfigKey, state)
}

func pruneDirectoryMonitorState(state map[string]directoryMonitorFileFingerprint, existingRoots []string) bool {
	if len(state) == 0 || len(existingRoots) == 0 {
		return false
	}
	changed := false
	for k, fp := range state {
		checkPath := strings.TrimSpace(fp.Path)
		if checkPath == "" {
			checkPath = k
		}
		cleanPath := filepath.Clean(checkPath)
		underExistingRoot := false
		for _, root := range existingRoots {
			if cleanPath == root || (root == "/" && strings.HasPrefix(cleanPath, "/")) || strings.HasPrefix(cleanPath, root+string(filepath.Separator)) {
				underExistingRoot = true
				break
			}
		}
		if !underExistingRoot {
			continue
		}
		if _, err := os.Stat(cleanPath); errors.Is(err, os.ErrNotExist) {
			delete(state, k)
			changed = true
		}
	}
	return changed
}

func trimDirectoryMonitorState(state map[string]directoryMonitorFileFingerprint, maxEntries int) {
	if maxEntries <= 0 || len(state) <= maxEntries {
		return
	}
	type kv struct {
		key string
		ts  int64
	}
	items := make([]kv, 0, len(state))
	for k, v := range state {
		items = append(items, kv{key: k, ts: v.ProcessedAt})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].ts < items[j].ts
	})
	removeCount := len(state) - maxEntries
	for i := 0; i < removeCount; i++ {
		delete(state, items[i].key)
	}
}
