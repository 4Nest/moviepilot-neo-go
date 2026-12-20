package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type autoDeleteMovedTorrentInput struct {
	DownloaderName    string
	TorHash           string
	Torrent           downloader.TorrentItem
	LocalTarget       string
	LocalRoot         string
	BoundType         domain.MediaType
	DestLocalPaths    []string
	CloudSuccessCount int
	SourceRoots       []string
}

func releaseSubscribeLeasesForMovedTorrent(subChain *chain.SubscribeChain, inputHash, targetHash string, item downloader.TorrentItem) {
	if subChain == nil {
		return
	}
	seen := make(map[string]struct{}, 6)
	rawList := []string{inputHash, targetHash, item.Hash, item.InfoHashV1, item.InfoHashV2}
	if v2 := downloader.NormalizeHash(item.InfoHashV2); len(v2) == 64 {
		rawList = append(rawList, v2[:40])
	}
	for _, raw := range rawList {
		nh := downloader.NormalizeHash(raw)
		if nh == "" {
			continue
		}
		if _, dup := seen[nh]; dup {
			continue
		}
		seen[nh] = struct{}{}
		subChain.ReleaseLeasesByHash(nh)
	}
}

// tryAutoDeleteMovedTorrent 在 move 整理全正片成功移走后，经由 Fail-Closed 磁盘核验与全下载器同路径辅种保护，
// 安全删除原下载任务及残留无害杂项，并按 SourceRoot 边界回收空下载子目录。
// 返回 true 表示原下载任务已成功删除并完成收尾；返回 false 时调用方应回退仅贴「已整理」标签并释放租约。
func tryAutoDeleteMovedTorrent(ctx context.Context, deps transferJobDeps, in autoDeleteMovedTorrentInput) bool {
	if deps.Downloader == nil || strings.TrimSpace(in.DownloaderName) == "" || strings.TrimSpace(in.TorHash) == "" {
		return false
	}

	// 条件 c)：成品已成功生成（本地至少一个成品存在，或云盘有成功落库记录）
	hasConfirmedOutput := in.CloudSuccessCount > 0
	if !hasConfirmedOutput {
		for _, dp := range in.DestLocalPaths {
			cleanDest := filepath.Clean(strings.TrimSpace(dp))
			if cleanDest == "" || cleanDest == "." {
				continue
			}
			if _, serr := os.Stat(cleanDest); serr == nil {
				hasConfirmedOutput = true
				break
			}
		}
	}
	if !hasConfirmedOutput {
		if deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：未确认目标成品存在，保留原任务并改贴「已整理」标签",
				"downloader", in.DownloaderName,
				"hash", in.TorHash,
				"name", in.Torrent.Name,
				"reason", "output_not_confirmed",
			)
		}
		return false
	}

	drv, derr := deps.Downloader.Get(in.DownloaderName)
	if derr != nil || drv == nil {
		if deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：无法获取下载器实例",
				"downloader", in.DownloaderName,
				"hash", in.TorHash,
				"reason", "downloader_unavailable",
			)
		}
		return false
	}

	// 按 BEP-52 Hybrid/v2 兼容口径定位真实主索引 Hash
	matchedTor, targetHash, found, ferr := downloader.FindTorrentInDriver(ctx, drv, in.TorHash)
	if ferr != nil || !found || targetHash == "" {
		if deps.Logger != nil {
			errStr := ""
			if ferr != nil {
				errStr = ferr.Error()
			}
			deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：未能在下载器定位原种子",
				"downloader", in.DownloaderName,
				"hash", in.TorHash,
				"name", in.Torrent.Name,
				"error", errStr,
				"reason", "torrent_not_found",
			)
		}
		return false
	}

	// 条件 d)：磁盘安全检查（Fail-Closed）——必须确认本地保存目录真实可访问且无其他残留正片视频/原盘
	saveRoots := collectMappedTorrentSaveRoots(deps.Downloader, in.DownloaderName, matchedTor, in.Torrent)
	accessibleSaveRoots := filterAccessibleLocalDirs(saveRoots)
	if len(accessibleSaveRoots) == 0 {
		if deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：种子本地保存目录不可访问（Fail-Closed），保留原任务并改贴「已整理」标签",
				"downloader", in.DownloaderName,
				"hash", targetHash,
				"name", matchedTor.Name,
				"save_path", matchedTor.SavePath,
				"reason", "save_root_inaccessible",
			)
		}
		return false
	}

	// 若单文件 localTarget 仍在磁盘上，直接阻断删种
	cleanLocalTarget := ""
	if strings.TrimSpace(in.LocalTarget) != "" {
		cleanLocalTarget = filepath.Clean(strings.TrimSpace(in.LocalTarget))
		if fi, lerr := os.Lstat(cleanLocalTarget); lerr == nil && !fi.IsDir() {
			if deps.Logger != nil {
				deps.Logger.InfoContext(ctx, "move 自动删种安全跳过：源视频文件仍在磁盘上，保留原任务并改贴「已整理」标签",
					"downloader", in.DownloaderName,
					"hash", targetHash,
					"name", matchedTor.Name,
					"target", cleanLocalTarget,
					"reason", "source_file_still_exists",
				)
			}
			return false
		}
	}

	torFiles, filesErr := drv.GetTorrentFiles(ctx, targetHash)
	if filesErr == nil && len(torFiles) > 0 {
		for _, f := range torFiles {
			fname := strings.TrimSpace(f.Name)
			if fname == "" || chain.IsIgnorableTorrentRemnantFile(fname) {
				continue
			}
			for _, root := range accessibleSaveRoots {
				cand := filepath.Clean(filepath.Join(root, fname))
				if _, lerr := os.Lstat(cand); lerr == nil {
					if deps.Logger != nil {
						deps.Logger.InfoContext(ctx, fmt.Sprintf("move 自动删种安全跳过：种子仍残留未移走的正片文件「%s」，保留原任务并改贴「已整理」标签", filepath.Base(fname)),
							"downloader", in.DownloaderName,
							"hash", targetHash,
							"name", matchedTor.Name,
							"remaining_file", fname,
							"reason", "remaining_feature_video",
						)
					}
					return false
				}
			}
		}
	} else {
		// GetTorrentFiles 不可用时对 localTarget 做 Fail-Closed 校验
		if cleanLocalTarget == "" {
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：无法读取种子文件清单且本地路径为空（Fail-Closed）",
					"downloader", in.DownloaderName,
					"hash", targetHash,
					"name", matchedTor.Name,
					"reason", "torrent_files_unavailable",
				)
			}
			return false
		}
		fi, lerr := os.Lstat(cleanLocalTarget)
		if lerr != nil && !os.IsNotExist(lerr) {
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：检查源路径状态失败（Fail-Closed）",
					"downloader", in.DownloaderName,
					"hash", targetHash,
					"target", cleanLocalTarget,
					"error", lerr.Error(),
					"reason", "stat_failed",
				)
			}
			return false
		}
		if lerr == nil {
			if !fi.IsDir() {
				return false
			}
			if rem := chain.CollectLocalVideoFilesForMedia(cleanLocalTarget, in.BoundType); len(rem) > 0 {
				if deps.Logger != nil {
					deps.Logger.InfoContext(ctx, fmt.Sprintf("move 自动删种安全跳过：目录仍含 %d 个未移走正片视频，保留原任务并改贴「已整理」标签", len(rem)),
						"downloader", in.DownloaderName,
						"hash", targetHash,
						"name", matchedTor.Name,
						"remaining_count", len(rem),
						"reason", "remaining_feature_video",
					)
				}
				return false
			}
		}
	}

	// 条件 e)：全下载器同路径辅种安全保护
	selfAnchors, selfFlatSaves := collectMappedTorrentContentAnchors(deps.Downloader, in.DownloaderName, matchedTor)
	selfExactFiles := buildMappedTorrentExactFileSet(accessibleSaveRoots, torFiles)
	if hasCrossSeed, peerDL, peerTor, scanErr := detectCrossSeedingPeer(ctx, deps.Downloader, in.DownloaderName, targetHash, in.TorHash, selfAnchors, selfFlatSaves, selfExactFiles); scanErr != nil {
		if deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：扫描下载器辅种信息失败（Fail-Closed），保留原任务并改贴「已整理」标签",
				"downloader", in.DownloaderName,
				"hash", targetHash,
				"name", matchedTor.Name,
				"peer_downloader", peerDL,
				"error", scanErr.Error(),
				"reason", "cross_seed_scan_failed",
			)
		}
		return false
	} else if hasCrossSeed {
		if deps.Logger != nil {
			deps.Logger.InfoContext(ctx, fmt.Sprintf("move 自动删种安全跳过：检测到同路径辅种（[%s] %s），已保留原任务并改贴「已整理」标签", peerDL, peerTor.Name),
				"downloader", in.DownloaderName,
				"hash", targetHash,
				"name", matchedTor.Name,
				"peer_downloader", peerDL,
				"peer_hash", peerTor.Hash,
				"peer_name", peerTor.Name,
				"reason", "cross_seed_detected",
			)
		}
		return false
	}

	// 满足 a)~e) 全部安全锁：执行删种（连同残留无害杂项）
	if _, rerr := drv.RemoveTorrents(ctx, []string{targetHash}, true); rerr != nil {
		if deps.Logger != nil {
			deps.Logger.WarnContext(ctx, fmt.Sprintf("move 自动删种失败，已回退贴「已整理」标签：%v", rerr),
				"downloader", in.DownloaderName,
				"hash", targetHash,
				"name", matchedTor.Name,
				"error", rerr.Error(),
			)
		}
		return false
	}

	// 释放订阅租约（覆盖原始 hash 与 BEP-52 Hybrid/v2 全部索引）
	if deps.SubscribeChain != nil {
		releaseSubscribeLeasesForMovedTorrent(deps.SubscribeChain, in.TorHash, targetHash, matchedTor)
	}

	// 按 SourceRoot 边界安全清理残留无害杂项并回收已变空的原下载子目录（带跨下载器活跃种子守卫 + qB 异步删文件窗口短重试）
	sourceRoots := make([]string, 0, len(in.SourceRoots)+len(accessibleSaveRoots))
	seenRoot := make(map[string]struct{}, len(in.SourceRoots)+len(accessibleSaveRoots))
	addSourceRoot := func(raw string) {
		cleanSR := filepath.Clean(strings.TrimSpace(raw))
		if cleanSR == "" || cleanSR == "." || cleanSR == "/" || !filepath.IsAbs(cleanSR) {
			return
		}
		key := strings.ToLower(filepath.ToSlash(cleanSR))
		if _, dup := seenRoot[key]; dup {
			return
		}
		seenRoot[key] = struct{}{}
		sourceRoots = append(sourceRoots, cleanSR)
	}
	for _, sr := range in.SourceRoots {
		addSourceRoot(sr)
	}
	for _, sr := range accessibleSaveRoots {
		addSourceRoot(sr)
	}

	var cleanupDirs []string
	var primaryTargetDirs []string
	seenDir := make(map[string]struct{}, len(selfAnchors)*2+2)
	addCleanupDir := func(raw string, isPrimary bool) {
		c := filepath.Clean(strings.TrimSpace(raw))
		if c == "" || c == "." || c == "/" || !filepath.IsAbs(c) {
			return
		}
		if isPrimary {
			primaryTargetDirs = append(primaryTargetDirs, c)
		}
		if _, dup := seenDir[c]; dup {
			return
		}
		seenDir[c] = struct{}{}
		cleanupDirs = append(cleanupDirs, c)
	}
	if cleanLocalTarget != "" {
		addCleanupDir(cleanLocalTarget, true)
		addCleanupDir(filepath.Dir(cleanLocalTarget), false)
	}
	for _, a := range selfAnchors {
		p := filepath.FromSlash(a)
		addCleanupDir(p, true)
		addCleanupDir(filepath.Dir(p), false)
	}
	sort.Slice(cleanupDirs, func(i, j int) bool {
		return len(cleanupDirs[i]) > len(cleanupDirs[j])
	})

	cleanLocalRoot := filepath.Clean(strings.TrimSpace(in.LocalRoot))
	if len(sourceRoots) > 0 && len(cleanupDirs) > 0 {
		runCleanupPass := func() {
			dlGuard := chain.NewActiveTorrentDirGuard(ctx, deps.Downloader)
			combinedGuard := func(dir string) bool {
				if cleanLocalRoot != "" && cleanLocalRoot != "." && strings.EqualFold(filepath.ToSlash(filepath.Clean(dir)), filepath.ToSlash(cleanLocalRoot)) {
					return true
				}
				if dlGuard != nil && dlGuard(dir) {
					return true
				}
				return false
			}
			for _, dir := range cleanupDirs {
				chain.CleanupHarmlessSourceDirParents(dir, sourceRoots, combinedGuard)
			}
		}

		runCleanupPass()
		// 应对 qB 等下载器异步删磁盘文件短暂窗口：若目标专属目录仍存在且仍在安全边界内，最多额外重试 2 次（间隔 150ms）
		for attempt := 0; attempt < 2; attempt++ {
			stillExists := false
			for _, pd := range primaryTargetDirs {
				if _, vErr := domain.ValidatePathStrictlyUnderRoots(pd, sourceRoots...); vErr != nil {
					continue
				}
				if st, serr := os.Lstat(pd); serr == nil && st.IsDir() {
					stillExists = true
					break
				}
			}
			if !stillExists {
				break
			}
			select {
			case <-ctx.Done():
				attempt = 2
			case <-time.After(150 * time.Millisecond):
				runCleanupPass()
			}
		}
	}

	if deps.Logger != nil {
		deps.Logger.InfoContext(ctx, fmt.Sprintf("move 整理完成且全部正片已移走，已自动删除原下载任务：%s", matchedTor.Name),
			"downloader", in.DownloaderName,
			"hash", targetHash,
			"name", matchedTor.Name,
		)
	}
	return true
}

func collectMappedTorrentSaveRoots(mgr *downloader.MultiManager, dlName string, items ...downloader.TorrentItem) []string {
	var raw []string
	for _, item := range items {
		if sp := strings.TrimSpace(item.MappedSavePath); sp != "" {
			raw = append(raw, sp)
		}
		if sp := strings.TrimSpace(item.SavePath); sp != "" {
			if mgr != nil {
				if mapped := strings.TrimSpace(mgr.MapToLocal(dlName, sp)); mapped != "" {
					raw = append(raw, mapped)
				}
			}
			raw = append(raw, sp)
		}
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, p := range raw {
		c := filepath.Clean(strings.TrimSpace(p))
		if c == "" || c == "." || c == "/" {
			continue
		}
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}

func filterAccessibleLocalDirs(roots []string) []string {
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		if st, err := os.Stat(r); err == nil && st.IsDir() {
			out = append(out, r)
		}
	}
	return out
}

func normalizeSlashPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	c := filepath.ToSlash(filepath.Clean(trimmed))
	if c == "" || c == "." || c == "/" {
		return ""
	}
	return strings.TrimRight(c, "/")
}

// collectMappedTorrentContentAnchors 收集种子经本地路径映射后的物理内容锚点；
// 明确排除 content_path == save_path（qB 不建子目录布局），防止将共享下载根目录误判为同路径辅种。
func collectMappedTorrentContentAnchors(mgr *downloader.MultiManager, dlName string, tor downloader.TorrentItem) (anchors []string, flatSavePaths []string) {
	saveSet := make(map[string]struct{}, 4)
	addSave := func(p string) {
		if n := normalizeSlashPath(p); n != "" {
			saveSet[n] = struct{}{}
		}
	}
	addSave(tor.MappedSavePath)
	addSave(tor.SavePath)
	if mgr != nil && strings.TrimSpace(tor.SavePath) != "" {
		addSave(mgr.MapToLocal(dlName, tor.SavePath))
	}

	rawContents := make([]string, 0, 4)
	if cp := strings.TrimSpace(tor.MappedContentPath); cp != "" {
		rawContents = append(rawContents, cp)
	}
	if cp := strings.TrimSpace(tor.ContentPath); cp != "" {
		if mgr != nil {
			rawContents = append(rawContents, mgr.MapToLocal(dlName, cp))
		}
		rawContents = append(rawContents, cp)
	}
	if len(rawContents) == 0 {
		if name := strings.TrimSpace(tor.Name); name != "" {
			for sp := range saveSet {
				rawContents = append(rawContents, filepath.Join(filepath.FromSlash(sp), name))
			}
		}
	}

	seenAnchor := make(map[string]struct{}, len(rawContents))
	seenFlat := make(map[string]struct{}, len(saveSet))
	for _, p := range rawContents {
		n := normalizeSlashPath(p)
		if n == "" {
			continue
		}
		if _, isSave := saveSet[n]; isSave {
			if _, ok := seenFlat[n]; !ok {
				seenFlat[n] = struct{}{}
				flatSavePaths = append(flatSavePaths, n)
			}
			continue
		}
		if _, ok := seenAnchor[n]; ok {
			continue
		}
		seenAnchor[n] = struct{}{}
		anchors = append(anchors, n)
	}
	return anchors, flatSavePaths
}

func buildMappedTorrentExactFileSet(saveRoots []string, files []downloader.TorrentFile) map[string]struct{} {
	if len(saveRoots) == 0 || len(files) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(files)*len(saveRoots))
	for _, f := range files {
		fname := strings.TrimSpace(f.Name)
		if fname == "" {
			continue
		}
		for _, root := range saveRoots {
			if n := normalizeSlashPath(filepath.Join(root, fname)); n != "" {
				out[n] = struct{}{}
			}
		}
	}
	return out
}

func anchorPathsOverlap(aList, bList []string) bool {
	for _, a := range aList {
		for _, b := range bList {
			if a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return true
			}
		}
	}
	return false
}

func anchorUnderFlatSaves(anchors, flatSaves []string) bool {
	for _, a := range anchors {
		for _, fs := range flatSaves {
			if a == fs || strings.HasPrefix(a, fs+"/") {
				return true
			}
		}
	}
	return false
}

func detectCrossSeedingPeer(
	ctx context.Context,
	mgr *downloader.MultiManager,
	selfDL, selfTargetHash, selfRawHash string,
	selfAnchors, selfFlatSaves []string,
	selfExactFiles map[string]struct{},
) (bool, string, downloader.TorrentItem, error) {
	for _, otherDL := range mgr.ListNames() {
		otherTors, lerr := mgr.ListTorrents(ctx, otherDL, downloader.ListFilter{})
		if lerr != nil {
			return false, otherDL, downloader.TorrentItem{}, lerr
		}
		var otherDrv downloader.Downloader
		for _, otherTor := range otherTors {
			if otherDL == selfDL {
				if _, ok := downloader.MatchTorrentByHash(otherTor, selfTargetHash); ok {
					continue
				}
				if _, ok := downloader.MatchTorrentByHash(otherTor, selfRawHash); ok {
					continue
				}
			}
			otherAnchors, otherFlatSaves := collectMappedTorrentContentAnchors(mgr, otherDL, otherTor)
			if anchorPathsOverlap(selfAnchors, otherAnchors) {
				return true, otherDL, otherTor, nil
			}
			needExactCheck := (len(selfFlatSaves) > 0 && (anchorPathsOverlap(selfFlatSaves, otherFlatSaves) || anchorUnderFlatSaves(otherAnchors, selfFlatSaves))) ||
				(len(otherFlatSaves) > 0 && anchorUnderFlatSaves(selfAnchors, otherFlatSaves))
			if !needExactCheck {
				continue
			}
			if otherDrv == nil {
				var gerr error
				otherDrv, gerr = mgr.Get(otherDL)
				if gerr != nil || otherDrv == nil {
					return false, otherDL, otherTor, fmt.Errorf("无法获取下载器实例 %s 校验辅种文件", otherDL)
				}
			}
			otherFiles, ferr := otherDrv.GetTorrentFiles(ctx, otherTor.Hash)
			if ferr != nil {
				return false, otherDL, otherTor, ferr
			}
			otherRoots := collectMappedTorrentSaveRoots(mgr, otherDL, otherTor)
			otherExact := buildMappedTorrentExactFileSet(otherRoots, otherFiles)
			for fp := range otherExact {
				if _, hit := selfExactFiles[fp]; hit {
					return true, otherDL, otherTor, nil
				}
				for _, a := range selfAnchors {
					if fp == a || strings.HasPrefix(fp, a+"/") {
						return true, otherDL, otherTor, nil
					}
				}
			}
		}
	}
	return false, "", downloader.TorrentItem{}, nil
}
