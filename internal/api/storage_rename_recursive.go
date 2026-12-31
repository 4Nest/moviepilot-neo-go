package api

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

const (
	maxRecursiveRenameDepth = 12
	maxRecursiveRenameFiles = 500
)

type recursiveRenameSummary struct {
	DirRenamed       bool     `json:"dir_renamed"`
	RenamedFiles     int      `json:"renamed_files"`
	RenamedSubtitles int      `json:"renamed_subtitles"`
	SkippedFiles     int      `json:"skipped_files"`
	FailedFiles      int      `json:"failed_files"`
	Errors           []string `json:"errors,omitempty"`
}

func (r recursiveRenameSummary) formatMessage(prefix string) string {
	parts := make([]string, 0, 4)
	if r.RenamedFiles > 0 {
		parts = append(parts, fmt.Sprintf("重命名 %d 个视频", r.RenamedFiles))
	}
	if r.RenamedSubtitles > 0 {
		parts = append(parts, fmt.Sprintf("联动 %d 个伴生字幕", r.RenamedSubtitles))
	}
	if r.SkippedFiles > 0 {
		parts = append(parts, fmt.Sprintf("跳过 %d 个", r.SkippedFiles))
	}
	if r.FailedFiles > 0 {
		parts = append(parts, fmt.Sprintf("失败 %d 个", r.FailedFiles))
	}
	if len(parts) == 0 {
		if r.DirRenamed {
			return prefix + "（目录内无可重命名的媒体文件）"
		}
		return "目录内无可重命名的媒体文件"
	}
	if r.DirRenamed && prefix != "" {
		return fmt.Sprintf("%s，目录内%s", prefix, strings.Join(parts, "、"))
	}
	return fmt.Sprintf("目录内文件自动重命名完成：%s", strings.Join(parts, "、"))
}

func isAutoRenameVideoExt(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".mkv", ".mp4", ".avi", ".ts", ".m2ts", ".mov", ".wmv", ".flv", ".webm", ".rmvb", ".mpg", ".mpeg", ".strm":
		return true
	default:
		return false
	}
}

func isAutoRenameSubtitleExt(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".ass", ".ssa", ".srt", ".sup", ".vtt", ".idx", ".sub":
		return true
	default:
		return false
	}
}

// matchCompanionSubtitleSuffix 判断 siblingName 是否为 videoStem 的同名伴生字幕，若是则返回其后缀（如 ".zh.ass" / ".srt"）。
func matchCompanionSubtitleSuffix(siblingName, videoStem string) (string, bool) {
	if videoStem == "" || len(siblingName) <= len(videoStem) {
		return "", false
	}
	ext := filepath.Ext(siblingName)
	if !isAutoRenameSubtitleExt(ext) {
		return "", false
	}
	if !strings.EqualFold(siblingName[:len(videoStem)], videoStem) {
		return "", false
	}
	rest := siblingName[len(videoStem):]
	if !strings.HasPrefix(rest, ".") {
		return "", false
	}
	return rest, true
}

type dirMediaCache struct {
	server        *Server
	ctx           context.Context
	rootMedia     *domain.MediaInfo
	rootMediaInit bool
	rootDirHint   string
	origDirHint   string
}

func cleanDirHint(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "." || s == ".." || s == "/" {
		return ""
	}
	return s
}

func newDirMediaCache(s *Server, ctx context.Context, rootDirName, fallbackDirName string) *dirMediaCache {
	rootHint := cleanDirHint(rootDirName)
	origHint := cleanDirHint(fallbackDirName)
	if rootHint == "" {
		rootHint = origHint
	}
	return &dirMediaCache{
		server:      s,
		ctx:         ctx,
		rootDirHint: rootHint,
		origDirHint: origHint,
	}
}

// dirChainFor 构造供 NeoLex 识别使用的父目录链（祖父 -> 父目录），在目录已改名后仍保留原始发布目录线索。
func (c *dirMediaCache) dirChainFor(virtualRelPath string) []string {
	rel := extractDirChain(virtualRelPath)
	if c == nil {
		return rel
	}
	// walkDir/walk 初始 relPrefix 已经是当前目录名（rootDirHint）或原始目录名（origDirHint），先去重剥离首段
	if len(rel) > 0 {
		if c.rootDirHint != "" && rel[0] == c.rootDirHint {
			rel = rel[1:]
		} else if c.origDirHint != "" && rel[0] == c.origDirHint {
			rel = rel[1:]
		}
	}

	var prefix []string
	switch {
	case c.rootDirHint != "" && c.origDirHint != "" && c.rootDirHint != c.origDirHint:
		// 保持 origDirHint 位于最贴近子目录/文件的作品目录位：
		// - extractWorkDirReleaseGroup 从末尾往前扫，跳过 Season 等结构目录后首个命中 origDirHint；
		// - parseDialectDArchiveCfg 从末尾往前扫，先从 origDirHint 取组名，再向上命中 rootDirHint 的标准片名与年份。
		prefix = []string{c.rootDirHint, c.origDirHint}
	case c.rootDirHint != "":
		prefix = []string{c.rootDirHint}
	case c.origDirHint != "":
		prefix = []string{c.origDirHint}
	default:
		return rel
	}

	out := make([]string, 0, len(prefix)+len(rel))
	out = append(out, prefix...)
	out = append(out, rel...)
	if len(out) > 4 {
		out = out[len(out)-4:]
	}
	return out
}

func (c *dirMediaCache) resolveRootMedia(sampleDirChain []string) *domain.MediaInfo {
	if c.rootMediaInit {
		return c.rootMedia
	}
	c.rootMediaInit = true
	if c.rootDirHint == "" {
		return nil
	}
	if c.server.deps.MediaChain != nil {
		// 仅使用当前目录名与结构子目录识别作品级元数据，避免改名前的旧发布目录名干扰新目录名识别
		rootChain := sampleDirChain
		if c.origDirHint != "" && c.origDirHint != c.rootDirHint && len(sampleDirChain) > 0 {
			filtered := make([]string, 0, len(sampleDirChain))
			for _, seg := range sampleDirChain {
				if seg == c.origDirHint {
					continue
				}
				filtered = append(filtered, seg)
			}
			rootChain = filtered
		}
		qCtx, cancel := context.WithTimeout(c.ctx, 8*time.Second)
		_, m, _ := c.server.deps.MediaChain.Recognize(qCtx, c.rootDirHint, "", rootChain, false)
		cancel()
		if m != nil && strings.TrimSpace(m.Title) != "" {
			c.rootMedia = m
		}
	}
	return c.rootMedia
}

// dirRenameHasSeasonEpisodeEvidence 判断文件级解析结果是否自带季集证据（SxxEyy / 纯季号 / 集号）。
// 目录递归重命名以该证据裁定媒体类型，避免目录名丢失季线索后整目录被当成电影。
func dirRenameHasSeasonEpisodeEvidence(parsed *domain.ParsedMedia) bool {
	if parsed == nil {
		return false
	}
	if parsed.BeginSeason != nil || parsed.BeginEpisode != nil {
		return true
	}
	if len(parsed.EpisodeList) > 0 || strings.TrimSpace(parsed.SeasonEpisode) != "" {
		return true
	}
	return false
}

// dirRenameMediaTypeConflicts 判断作品级元数据类型是否与文件级季集证据冲突。
// 文件明确带季集却拿到电影元数据，说明作品级识别（多由已改名的规范目录名触发）命中了同名电影，
// 该元数据不可用于渲染剧集文件名，调用方应丢弃并回落文件级识别。
func dirRenameMediaTypeConflicts(parsed *domain.ParsedMedia, media *domain.MediaInfo) bool {
	if media == nil || media.Type != domain.MediaTypeMovie {
		return false
	}
	return dirRenameHasSeasonEpisodeEvidence(parsed)
}

// computeRecommendedFileName 为目录内的单个媒体文件渲染推荐纯文件名（仅文件末段，不含路径，保留原扩展名）。
func (c *dirMediaCache) computeRecommendedFileName(virtualRelPath, fileName string) (string, bool) {
	ext := filepath.Ext(fileName)
	if !isAutoRenameVideoExt(ext) {
		return "", false
	}
	dirChain := c.dirChainFor(virtualRelPath)
	var parsed *domain.ParsedMedia
	var media *domain.MediaInfo

	if c.server.deps.Recognizer != nil {
		parsed, _ = c.server.deps.Recognizer.Parse(c.ctx, fileName, "", dirChain, true)
	}
	if parsed == nil {
		return "", false
	}
	// 优先复用目录级识别到的标准作品信息，避免几十集重复查询 TMDB；
	// 但目录名被改成规范名后可能丢失 Sxx 季线索，目录级识别会命中同名电影，
	// 此时以文件自带的季集证据为准丢弃该结果，回落到文件级识别重新定类型（Issue #337）。
	rootMedia := c.resolveRootMedia(dirChain)
	rootMediaConflicted := false
	if rootMedia != nil && dirRenameMediaTypeConflicts(parsed, rootMedia) {
		// 目录名丢失季线索后目录级识别命中了同名电影，该结果已被文件季集证据证伪：丢弃缓存并回落文件级识别
		rootMedia = nil
		c.rootMedia = nil
		rootMediaConflicted = true
	}
	if rootMedia != nil {
		mCopy := *rootMedia
		media = &mCopy
	} else if c.server.deps.MediaChain != nil {
		qCtx, cancel := context.WithTimeout(c.ctx, 8*time.Second)
		p2, m2, _ := c.server.deps.MediaChain.Recognize(qCtx, fileName, "", dirChain, true)
		cancel()
		if p2 != nil {
			parsed = p2
		}
		if m2 != nil {
			media = m2
			// 仅当原目录级结果因季集冲突被清除时，才用有效的文件级结果回填为目录级基准，
			// 避免多作品聚合目录（resolveRootMedia 本身为 nil）将首个文件的元数据误套用到同目录后续不同作品。
			if rootMediaConflicted && strings.TrimSpace(m2.Title) != "" && !dirRenameMediaTypeConflicts(parsed, m2) {
				mCopy := *m2
				c.rootMedia = &mCopy
			}
		}
	}

	mType := parsed.Type
	if media != nil && media.Type != "" && media.Type != domain.MediaTypeUnknown {
		mType = media.Type
	}
	if dirRenameMediaTypeConflicts(parsed, media) {
		mType = domain.MediaTypeTV
	}
	if mType == "" || mType == domain.MediaTypeUnknown {
		if dirRenameHasSeasonEpisodeEvidence(parsed) {
			mType = domain.MediaTypeTV
		} else {
			mType = domain.MediaTypeMovie
		}
	}
	// 兜底识别仍返回电影元数据时改用文件级解析结果渲染，避免剧集套用电影片名与电影模板
	if dirRenameMediaTypeConflicts(parsed, media) {
		media = nil
	}
	if media == nil {
		title := strings.TrimSpace(parsed.Title)
		if title == "" {
			return "", false
		}
		media = &domain.MediaInfo{
			Title: title,
			Year:  parsed.Year,
			Type:  mType,
		}
	}
	if media.Category == "" && c.server.deps.CategoryMatcher != nil {
		media.Category = strings.TrimSpace(c.server.deps.CategoryMatcher.MatchMediaInfo(media))
	}

	tpl := c.server.loadConfiguredRenameFormat(c.ctx, mType)
	ctxMap := metainfo.BuildRenameContext(parsed, media, ext)
	chain.EnrichRenameContextWithEpisodeMeta(c.ctx, c.server.deps.MediaChain, tpl, ctxMap, parsed, media)
	rendered, err := metainfo.RenderRenamePath(tpl, ctxMap, "")
	if err != nil || strings.TrimSpace(rendered) == "" {
		return "", false
	}
	rendered = metainfo.ApplyTransferRenameHook(c.ctx, c.server.transferRenameHooks(), tpl, ctxMap, media, rendered, "")
	normOut := strings.Trim(strings.ReplaceAll(rendered, `\`, "/"), "/")
	base := strings.TrimSpace(path.Base(normOut))
	if base == "" || base == "." || base == "/" || !isValidSingleEntryName(base) {
		return "", false
	}
	// 确保原文件扩展名保持一致（例如 .strm 不被误改）
	if !strings.EqualFold(filepath.Ext(base), ext) {
		if curExt := filepath.Ext(base); curExt != "" {
			base = strings.TrimSuffix(base, curExt) + ext
		} else {
			base += ext
		}
	}
	return base, true
}

// autoRenameDirFilesLocal 安全递归重命名本地目录内的视频文件及同名伴生字幕（跳过符号链接与已存在目标）。
func (s *Server) autoRenameDirFilesLocal(ctx context.Context, rootDir, origDirName string) recursiveRenameSummary {
	var summary recursiveRenameSummary
	rootClean := filepath.Clean(rootDir)
	info, err := os.Lstat(rootClean)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return summary
	}

	cache := newDirMediaCache(s, ctx, filepath.Base(rootClean), origDirName)
	processed := 0

	var walkDir func(dirPath string, relPrefix string, depth int)
	walkDir = func(dirPath string, relPrefix string, depth int) {
		if depth > maxRecursiveRenameDepth || processed >= maxRecursiveRenameFiles || ctx.Err() != nil {
			return
		}
		entries, rerr := os.ReadDir(dirPath)
		if rerr != nil {
			summary.FailedFiles++
			summary.Errors = append(summary.Errors, rerr.Error())
			return
		}

		// 收集同目录文件映射，用于伴生字幕联动和目标防冲突检查
		existingLower := make(map[string]bool, len(entries))
		var regularFiles []string
		var subDirs []string
		for _, ent := range entries {
			name := ent.Name()
			if name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			full := filepath.Join(dirPath, name)
			st, serr := os.Lstat(full)
			if serr != nil || st.Mode()&os.ModeSymlink != 0 {
				continue
			}
			existingLower[strings.ToLower(name)] = true
			if st.IsDir() {
				if !strings.EqualFold(name, "BDMV") && !strings.EqualFold(name, "CERTIFICATE") {
					subDirs = append(subDirs, name)
				}
			} else if st.Mode().IsRegular() {
				regularFiles = append(regularFiles, name)
			}
		}

		for _, fname := range regularFiles {
			if processed >= maxRecursiveRenameFiles || ctx.Err() != nil {
				break
			}
			ext := filepath.Ext(fname)
			if !isAutoRenameVideoExt(ext) {
				continue
			}
			processed++
			virtualRel := path.Join(relPrefix, fname)
			newName, ok := cache.computeRecommendedFileName(virtualRel, fname)
			if !ok || newName == fname {
				summary.SkippedFiles++
				continue
			}
			srcFull := filepath.Join(dirPath, fname)
			dstFull := filepath.Join(dirPath, newName)
			if s.isBlockedSensitivePath(dstFull) {
				summary.SkippedFiles++
				continue
			}
			if !strings.EqualFold(newName, fname) && existingLower[strings.ToLower(newName)] {
				summary.SkippedFiles++
				continue
			}
			if _, lerr := os.Lstat(dstFull); lerr == nil {
				summary.SkippedFiles++
				continue
			}
			if err := renameLocalFileNoOverwrite(srcFull, dstFull); err != nil {
				summary.FailedFiles++
				if len(summary.Errors) < 10 {
					summary.Errors = append(summary.Errors, fmt.Sprintf("%s: %v", fname, err))
				}
				continue
			}
			delete(existingLower, strings.ToLower(fname))
			existingLower[strings.ToLower(newName)] = true
			summary.RenamedFiles++

			// 同步重命名同目录同名伴生字幕文件
			oldStem := strings.TrimSuffix(fname, ext)
			newStem := strings.TrimSuffix(newName, filepath.Ext(newName))
			for _, sib := range regularFiles {
				if sib == fname {
					continue
				}
				suffix, matched := matchCompanionSubtitleSuffix(sib, oldStem)
				if !matched {
					continue
				}
				newSubName := newStem + suffix
				if newSubName == sib || !isValidSingleEntryName(newSubName) {
					continue
				}
				if !strings.EqualFold(newSubName, sib) && existingLower[strings.ToLower(newSubName)] {
					continue
				}
				subSrc := filepath.Join(dirPath, sib)
				subDst := filepath.Join(dirPath, newSubName)
				if _, serr := os.Lstat(subDst); serr == nil {
					continue
				}
				if err := renameLocalFileNoOverwrite(subSrc, subDst); err == nil {
					delete(existingLower, strings.ToLower(sib))
					existingLower[strings.ToLower(newSubName)] = true
					summary.RenamedSubtitles++
				}
			}
		}

		for _, sd := range subDirs {
			walkDir(filepath.Join(dirPath, sd), path.Join(relPrefix, sd), depth+1)
		}
	}

	walkDir(rootClean, filepath.Base(rootClean), 0)
	return summary
}

func renameLocalFileNoOverwrite(srcFull, dstFull string) error {
	if lErr := os.Link(srcFull, dstFull); lErr == nil {
		if rErr := os.Remove(srcFull); rErr != nil {
			_ = os.Remove(dstFull)
			return rErr
		}
		return nil
	} else if os.IsExist(lErr) {
		return lErr
	}
	if _, lerr := os.Lstat(dstFull); lerr == nil {
		return os.ErrExist
	}
	return os.Rename(srcFull, dstFull)
}

type cloudDirEntry struct {
	FileID string
	Name   string
	Path   string
	IsDir  bool
}

func (s *Server) autoRenameDirFilesCloud(
	ctx context.Context,
	storage string,
	rootID, rootDisplayPath, origDirName string,
	listFn func(ctx context.Context, dirID, dirPath string) ([]cloudDirEntry, error),
	renameFn func(ctx context.Context, fileID, newName string) error,
) recursiveRenameSummary {
	var summary recursiveRenameSummary
	rootName := path.Base(cleanCloudDisplayPath(rootDisplayPath))
	if rootName == "" || rootName == "/" || rootName == "." {
		rootName = origDirName
	}
	cache := newDirMediaCache(s, ctx, rootName, origDirName)
	processed := 0

	var walk func(dirID, dirPath, relPrefix string, depth int)
	walk = func(dirID, dirPath, relPrefix string, depth int) {
		if depth > maxRecursiveRenameDepth || processed >= maxRecursiveRenameFiles || ctx.Err() != nil {
			return
		}
		entries, err := listFn(ctx, dirID, dirPath)
		if err != nil {
			summary.FailedFiles++
			if len(summary.Errors) < 10 {
				summary.Errors = append(summary.Errors, err.Error())
			}
			return
		}
		existingLower := make(map[string]bool, len(entries))
		var files []cloudDirEntry
		var dirs []cloudDirEntry
		for _, ent := range entries {
			if ent.Name == "" || strings.HasPrefix(ent.Name, ".") {
				continue
			}
			existingLower[strings.ToLower(ent.Name)] = true
			if ent.IsDir {
				if !strings.EqualFold(ent.Name, "BDMV") && !strings.EqualFold(ent.Name, "CERTIFICATE") {
					dirs = append(dirs, ent)
				}
			} else {
				files = append(files, ent)
			}
		}

		for _, f := range files {
			if processed >= maxRecursiveRenameFiles || ctx.Err() != nil {
				break
			}
			ext := filepath.Ext(f.Name)
			if !isAutoRenameVideoExt(ext) {
				continue
			}
			processed++
			virtualRel := path.Join(relPrefix, f.Name)
			newName, ok := cache.computeRecommendedFileName(virtualRel, f.Name)
			if !ok || newName == f.Name {
				summary.SkippedFiles++
				continue
			}
			if !strings.EqualFold(newName, f.Name) && existingLower[strings.ToLower(newName)] {
				summary.SkippedFiles++
				continue
			}
			if err := renameFn(ctx, f.FileID, newName); err != nil {
				summary.FailedFiles++
				if len(summary.Errors) < 10 {
					summary.Errors = append(summary.Errors, fmt.Sprintf("%s: %v", f.Name, err))
				}
				continue
			}
			delete(existingLower, strings.ToLower(f.Name))
			existingLower[strings.ToLower(newName)] = true
			summary.RenamedFiles++
			oldFilePath := cleanCloudDisplayPath(path.Join(dirPath, f.Name))
			newFilePath := cleanCloudDisplayPath(path.Join(dirPath, newName))
			s.invalidateCloudCacheForNode(ctx, storage, f.FileID, oldFilePath, newFilePath)
			s.syncStrmOnCloudMoveOrRename(ctx, storage, f.FileID, oldFilePath, newFilePath, false)

			oldStem := strings.TrimSuffix(f.Name, ext)
			newStem := strings.TrimSuffix(newName, filepath.Ext(newName))
			for _, sib := range files {
				if sib.FileID == f.FileID || sib.Name == f.Name {
					continue
				}
				suffix, matched := matchCompanionSubtitleSuffix(sib.Name, oldStem)
				if !matched {
					continue
				}
				newSubName := newStem + suffix
				if newSubName == sib.Name || !isValidSingleEntryName(newSubName) {
					continue
				}
				if !strings.EqualFold(newSubName, sib.Name) && existingLower[strings.ToLower(newSubName)] {
					continue
				}
				if err := renameFn(ctx, sib.FileID, newSubName); err == nil {
					delete(existingLower, strings.ToLower(sib.Name))
					existingLower[strings.ToLower(newSubName)] = true
					summary.RenamedSubtitles++
					oldSubPath := cleanCloudDisplayPath(path.Join(dirPath, sib.Name))
					newSubPath := cleanCloudDisplayPath(path.Join(dirPath, newSubName))
					s.invalidateCloudCacheForNode(ctx, storage, sib.FileID, oldSubPath, newSubPath)
				}
			}
		}

		for _, d := range dirs {
			nextPath := d.Path
			if strings.TrimSpace(nextPath) == "" {
				nextPath = path.Join(dirPath, d.Name)
			}
			walk(d.FileID, nextPath, path.Join(relPrefix, d.Name), depth+1)
		}
	}

	walk(rootID, cleanCloudDisplayPath(rootDisplayPath), rootName, 0)
	return summary
}

func (s *Server) autoRenameDirFilesCloud115(ctx context.Context, rootFID, rootDisplayPath, origDirName string) recursiveRenameSummary {
	if s.deps.Cloud115 == nil || !s.deps.Cloud115.HasOpenAPIChannel() || strings.TrimSpace(rootFID) == "" {
		return recursiveRenameSummary{}
	}
	return s.autoRenameDirFilesCloud(
		ctx,
		"u115",
		rootFID,
		rootDisplayPath,
		origDirName,
		func(lctx context.Context, dirID, dirPath string) ([]cloudDirEntry, error) {
			qCtx, cancel := context.WithTimeout(lctx, 15*time.Second)
			defer cancel()
			items, err := s.deps.Cloud115.ListDirLimited(qCtx, domain.QoSP0Realtime, dirID, dirPath, 2000)
			if err != nil {
				return nil, err
			}
			out := make([]cloudDirEntry, 0, len(items))
			for _, it := range items {
				name := strings.TrimSpace(it.Name)
				if name == "" {
					name = path.Base(cleanCloudDisplayPath(it.Path))
				}
				out = append(out, cloudDirEntry{
					FileID: strings.TrimSpace(it.FileID),
					Name:   name,
					Path:   cleanCloudDisplayPath(it.Path),
					IsDir:  it.IsDir,
				})
			}
			return out, nil
		},
		func(rctx context.Context, fileID, newName string) error {
			return s.deps.Cloud115.Rename(rctx, fileID, newName)
		},
	)
}

func (s *Server) autoRenameDirFilesCloud139(ctx context.Context, rootFID, rootDisplayPath, origDirName string) recursiveRenameSummary {
	if s.deps.Cloud139 == nil || !s.deps.Cloud139.HasAuth() || strings.TrimSpace(rootFID) == "" {
		return recursiveRenameSummary{}
	}
	return s.autoRenameDirFilesCloud(
		ctx,
		"u139",
		rootFID,
		rootDisplayPath,
		origDirName,
		func(lctx context.Context, dirID, dirPath string) ([]cloudDirEntry, error) {
			qCtx, cancel := context.WithTimeout(lctx, 20*time.Second)
			defer cancel()
			items, err := s.deps.Cloud139.ListDir(qCtx, dirID, dirPath)
			if err != nil {
				return nil, err
			}
			out := make([]cloudDirEntry, 0, len(items))
			for _, it := range items {
				name := strings.TrimSpace(it.Name)
				if name == "" {
					name = path.Base(cleanCloudDisplayPath(it.Path))
				}
				out = append(out, cloudDirEntry{
					FileID: strings.TrimSpace(it.FileID),
					Name:   name,
					Path:   cleanCloudDisplayPath(it.Path),
					IsDir:  it.IsDir,
				})
			}
			return out, nil
		},
		func(rctx context.Context, fileID, newName string) error {
			return s.deps.Cloud139.Rename(rctx, fileID, newName, false)
		},
	)
}

func (s *Server) autoRenameDirFilesCloudGuangya(ctx context.Context, rootFID, rootDisplayPath, origDirName string) recursiveRenameSummary {
	if s.deps.CloudGuangya == nil || !s.deps.CloudGuangya.HasAuth() || strings.TrimSpace(rootFID) == "" {
		return recursiveRenameSummary{}
	}
	return s.autoRenameDirFilesCloud(
		ctx,
		"guangya",
		rootFID,
		rootDisplayPath,
		origDirName,
		func(lctx context.Context, dirID, dirPath string) ([]cloudDirEntry, error) {
			qCtx, cancel := context.WithTimeout(lctx, 20*time.Second)
			defer cancel()
			items, err := s.deps.CloudGuangya.ListDir(qCtx, dirID, dirPath)
			if err != nil {
				return nil, err
			}
			out := make([]cloudDirEntry, 0, len(items))
			for _, it := range items {
				name := strings.TrimSpace(it.Name)
				if name == "" {
					name = path.Base(cleanCloudDisplayPath(it.Path))
				}
				out = append(out, cloudDirEntry{
					FileID: strings.TrimSpace(it.FileID),
					Name:   name,
					Path:   cleanCloudDisplayPath(it.Path),
					IsDir:  it.IsDir,
				})
			}
			return out, nil
		},
		func(rctx context.Context, fileID, newName string) error {
			return s.deps.CloudGuangya.Rename(rctx, fileID, newName)
		},
	)
}

func (s *Server) autoRenameDirFilesCloudGDrive(ctx context.Context, rootFID, rootDisplayPath, origDirName string) recursiveRenameSummary {
	if s.deps.CloudGDrive == nil || !s.deps.CloudGDrive.HasAuth() || strings.TrimSpace(rootFID) == "" {
		return recursiveRenameSummary{}
	}
	return s.autoRenameDirFilesCloud(
		ctx,
		"gdrive",
		rootFID,
		rootDisplayPath,
		origDirName,
		func(lctx context.Context, dirID, dirPath string) ([]cloudDirEntry, error) {
			qCtx, cancel := context.WithTimeout(lctx, 20*time.Second)
			defer cancel()
			items, err := s.deps.CloudGDrive.ListDir(qCtx, dirID, dirPath)
			if err != nil {
				return nil, err
			}
			out := make([]cloudDirEntry, 0, len(items))
			for _, it := range items {
				name := strings.TrimSpace(it.Name)
				if name == "" {
					name = path.Base(cleanCloudDisplayPath(it.Path))
				}
				out = append(out, cloudDirEntry{
					FileID: strings.TrimSpace(it.FileID),
					Name:   name,
					Path:   cleanCloudDisplayPath(it.Path),
					IsDir:  it.IsDir,
				})
			}
			return out, nil
		},
		func(rctx context.Context, fileID, newName string) error {
			return s.deps.CloudGDrive.Rename(rctx, fileID, newName)
		},
	)
}
