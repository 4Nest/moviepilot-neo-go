package strm

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// SyncMapping 描述一条「115 云端目录 ↔ 本地 STRM 目录」的同步映射规则。
// Source="directory" 表示自动从「目录设置 Directories」中目标存储为 115 的规则继承；
// Source="custom" 表示用户在 STRM 维护面板额外补充的纯云盘监控目录。
type SyncMapping struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Source        string `json:"source"` // directory | custom
	StorageSlug   string `json:"storage_slug"`
	CloudDir      string `json:"cloud_dir"`
	StrmDir       string `json:"strm_dir"`
	Enabled       bool   `json:"enabled"`
	AutoSync      bool   `json:"auto_sync"`
	DirectoryName string `json:"directory_name,omitempty"`
	// EmbyServer 指定本次 STRM 生成/刷新目标媒体服务器；留空表示默认（参与自动链路的非 strm_only 媒体服）。
	EmbyServer string `json:"emby_server,omitempty"`
}

// CloudEntry 表示从网盘目录列举出的单个文件或目录元数据（L2 窄 DTO，不耦合具体云盘 SDK）。
type CloudEntry struct {
	FileID     string
	ParentCID  string
	Name       string
	Path       string
	PickCode   string
	SHA1       string
	Size       int64
	IsDir      bool
	ModifyTime int64
}

// CloudDirLister 列举云端指定目录的直接子项（由 L4 注入 cloud115.Client.ListDir(QoSP2Backfill)）。
type CloudDirLister func(ctx context.Context, storageSlug, cid, cloudPath string) ([]CloudEntry, error)

// CloudPathResolver 解析云端路径对应的目录 CID（由 L4 注入 cloud115.Client.GetItemStrict）。
type CloudPathResolver func(ctx context.Context, storageSlug, cloudPath string) (cid string, err error)

// CloudCacheRecorder 将扫描到的云端目录树节点回写至本地 cloud_file_cache。
type CloudCacheRecorder func(ctx context.Context, storageSlug string, entry CloudEntry)

// CloudCacheBatchRecorder 将整目录的云端节点单事务批量回写至 cloud_file_cache，消除 3 万文件逐行写事务风暴。
type CloudCacheBatchRecorder func(ctx context.Context, storageSlug string, entries []CloudEntry)

// GenerateMode 定义 STRM 扫描生成器的覆盖与清理行为。
type GenerateMode string

const (
	GenerateModeIncremental GenerateMode = "incremental" // 仅补齐新增/变更，未变保留 mtime
	GenerateModeOverwrite   GenerateMode = "overwrite"   // 强制覆写全部目标 .strm
	GenerateModeSyncClean   GenerateMode = "sync_clean"  // 补齐新增/变更 + 安全清理目标目录内多余孤儿 .strm
)

// GenerateRequest 表示一次单目录或多映射全量 STRM 扫描生成请求。
type GenerateRequest struct {
	Mappings        []SyncMapping        `json:"mappings"`
	AllMappings     []SyncMapping        `json:"all_mappings,omitempty"` // 可选全量映射清单，用于共享 strm_dir 下单目录 sync_clean 识别兄弟映射防止误删
	Mode            GenerateMode         `json:"mode"`                   // incremental | overwrite | sync_clean | directory_tree
	StagingPrefixes []string             `json:"staging_prefixes,omitempty"`
	Filter          StrmFilterConfig     `json:"filter,omitempty"`
	DeleteFuse      StrmDeleteFuseConfig `json:"delete_fuse,omitempty"`
	NumThreads      int                  `json:"num_threads,omitempty"` // 目录树模式写入并发（0 = 串行）
}

// strmRootCleanAgg 汇总单个 STRM 根目录本轮生成集合，用于 sync_clean 孤儿清理。
type strmRootCleanAgg struct {
	root      string
	generated map[string]bool
	mappings  []SyncMapping
	hadErrors bool
}

// GenerateStatus 描述当前/最近一次 STRM 生成任务的实时进度快照。
type GenerateStatus struct {
	Running           bool      `json:"running"`
	Mode              string    `json:"mode"`
	CurrentDir        string    `json:"current_dir,omitempty"`
	MappingsTotal     int       `json:"mappings_total"`
	MappingsDone      int       `json:"mappings_done"`
	ScannedDirs       int       `json:"scanned_dirs"`
	ScannedFiles      int       `json:"scanned_files"`
	Created           int       `json:"created"`
	Updated           int       `json:"updated"`
	Unchanged         int       `json:"unchanged"`
	SkippedBDMV       int       `json:"skipped_bdmv"`
	SkippedStaging    int       `json:"skipped_staging"`
	SkippedFiltered   int       `json:"skipped_filtered"`
	CleanedOrphans    int       `json:"cleaned_orphans"`
	DeleteFuseTripped bool      `json:"delete_fuse_tripped,omitempty"`
	Errors            int       `json:"errors"`
	LastError         string    `json:"last_error,omitempty"`
	StartedAt         time.Time `json:"started_at,omitempty"`
	FinishedAt        time.Time `json:"finished_at,omitempty"`
}

// SupportedStrmVideoExts 定义生成 .strm 所识别的视频扩展名集合（不含 .iso 与原盘碎片单独盲扫）。
var SupportedStrmVideoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".ts": true, ".m2ts": true,
	".avi": true, ".mov": true, ".wmv": true, ".flv": true,
	".rmvb": true, ".webm": true, ".m4v": true, ".mpg": true, ".mpeg": true,
	// 补齐 115 常见视频扩展名（3gp/asf/tp/f4v）。
	".3gp": true, ".asf": true, ".tp": true, ".f4v": true,
}

// IsSupportedStrmVideoExt 判断文件名或扩展名是否属于可生成 STRM 的视频格式。
func IsSupportedStrmVideoExt(nameOrExt string) bool {
	ext := strings.ToLower(strings.TrimSpace(path.Ext(nameOrExt)))
	if ext == "" {
		ext = strings.ToLower(strings.TrimSpace(nameOrExt))
	}
	return SupportedStrmVideoExts[ext]
}

// IsStagingCloudPath 判断云端路径是否位于中转目录黑名单（禁止生成死链 STRM）。
func IsStagingCloudPath(cloudPath string, customPrefixes []string) bool {
	prefixes := customPrefixes
	if len(prefixes) == 0 {
		prefixes = []string{"/BT", "/AnimeBT", "/Offline", "/云下载", "/TempStream"}
	}
	clean := path.Clean("/" + strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(cloudPath), `\`, "/"), "/"))
	for _, p := range prefixes {
		np := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(p), "/"))
		if np == "/" {
			continue
		}
		if clean == np || strings.HasPrefix(clean, np+"/") {
			return true
		}
	}
	return false
}

func canonicalSyncStorageSlug(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "u115", "115", "cloud115":
		return "u115"
	case "u139", "139", "139yun", "cloud139", "mobile139":
		return "u139"
	case "guangya", "guangyapan", "uguangya", "gyp", "gy":
		return "guangya"
	case "gdrive", "googledrive", "google_drive", "google-drive", "google drive", "gd", "cloudgdrive", "谷歌云盘":
		return "gdrive"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// FilterSyncMappingsByStorage 按云盘存储标识过滤 STRM 同步映射，防止多云共用相同 cloud_dir 时串盘落错本地目录。
// storageSlug 为空时原样返回（保持兼容）；映射的 StorageSlug 为空时默认视为 u115。
func FilterSyncMappingsByStorage(mappings []SyncMapping, storageSlug string) []SyncMapping {
	want := canonicalSyncStorageSlug(storageSlug)
	if want == "" {
		return mappings
	}
	out := make([]SyncMapping, 0, len(mappings))
	for _, m := range mappings {
		ms := canonicalSyncStorageSlug(m.StorageSlug)
		if ms == "" && want == "u115" {
			ms = "u115"
		}
		if ms == want {
			out = append(out, m)
		}
	}
	return out
}

// MatchMappingForCloudPathForStorage 先按 storageSlug 过滤启用映射，再按最长 CloudDir 前缀推导本地 .strm 路径。
func MatchMappingForCloudPathForStorage(storageSlug, cloudPath string, mappings []SyncMapping, fallbackProjector domain.PathProjector) (strmPath string, rel domain.MediaRelPath, mapping *SyncMapping, ok bool) {
	filtered := FilterSyncMappingsByStorage(mappings, storageSlug)
	return MatchMappingForCloudPath(cloudPath, filtered, fallbackProjector)
}

// stripCloudRootPrefix 严格按目录边界从 cloudPath 剥离 cloudRoot 前缀：
//   - 当 cloudRoot == "/" 时剥离前导斜杠；
//   - 当 cloudRoot 为非根目录时，要求规范化后的 cloudPath 严格以 cloudRoot + "/" 开头，
//     防止 /media/Tv2/... 被 /media/Tv 误匹配，或前缀不匹配/大小写漂移时静默回退全路径造成嵌套错位。
func stripCloudRootPrefix(cloudPath, cloudRoot string) (string, bool) {
	rawPath := strings.TrimSpace(strings.ReplaceAll(cloudPath, `\`, "/"))
	if rawPath == "" || domain.HasDotDotSegment(rawPath) {
		return "", false
	}
	normPath := path.Clean("/" + strings.TrimLeft(rawPath, "/"))
	if normPath == "/" {
		return "", false
	}
	rawRoot := strings.TrimSpace(strings.ReplaceAll(cloudRoot, `\`, "/"))
	if domain.HasDotDotSegment(rawRoot) {
		return "", false
	}
	normRoot := path.Clean("/" + strings.TrimLeft(rawRoot, "/"))
	if normRoot == "/" {
		rel := strings.TrimLeft(normPath, "/")
		return rel, rel != ""
	}
	prefix := normRoot + "/"
	if !strings.HasPrefix(normPath, prefix) {
		return "", false
	}
	rel := strings.TrimLeft(strings.TrimPrefix(normPath, prefix), "/")
	return rel, rel != ""
}

// MatchMappingForCloudPath 在启用映射中按最长 CloudDir 前缀匹配，推导对应的本地 .strm 绝对路径与 MediaRelPath。
func MatchMappingForCloudPath(cloudPath string, mappings []SyncMapping, fallbackProjector domain.PathProjector) (strmPath string, rel domain.MediaRelPath, mapping *SyncMapping, ok bool) {
	normCloud := path.Clean("/" + strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(cloudPath), `\`, "/"), "/"))
	if normCloud == "/" {
		return "", "", nil, false
	}
	var best *SyncMapping
	bestLen := -1
	for i := range mappings {
		m := &mappings[i]
		if !m.Enabled {
			continue
		}
		cDir := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(m.CloudDir), "/"))
		if cDir == "/" {
			if bestLen < 1 {
				best = m
				bestLen = 1
			}
			continue
		}
		if normCloud == cDir || strings.HasPrefix(normCloud, cDir+"/") {
			if len(cDir) > bestLen {
				best = m
				bestLen = len(cDir)
			}
		}
	}
	if best == nil {
		return "", "", nil, false
	}
	cDir := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(best.CloudDir), "/"))
	subRel, okPrefix := stripCloudRootPrefix(normCloud, cDir)
	if !okPrefix || subRel == "" {
		return "", "", best, false
	}
	subMediaRel, err := domain.NewMediaRelPath(subRel)
	if err != nil {
		return "", "", best, false
	}
	strmDir := strings.TrimSpace(best.StrmDir)
	if strmDir == "" {
		strmDir = fallbackProjector.StrmRoot
	}
	targetStrm := filepath.Join(strmDir, filepath.FromSlash(subMediaRel.WithStrmExt().String()))
	return targetStrm, subMediaRel, best, true
}

// Generator 负责对 115 等云端目录执行 P2 限速 BFS 扫描生成与同步清理 STRM，支持实时进度查询与取消。
type Generator struct {
	writer             *Writer
	store              domain.StrmMetaStore
	lister             CloudDirLister
	treeLister         CloudTreeLister
	treeCapable        func(storageSlug string) bool
	resolver           CloudPathResolver
	cacheRecorder      CloudCacheRecorder
	batchCacheRecorder CloudCacheBatchRecorder
	logger             *slog.Logger

	mu     sync.RWMutex
	status GenerateStatus
	cancel context.CancelFunc
}

func NewGenerator(writer *Writer, store domain.StrmMetaStore, lister CloudDirLister, resolver CloudPathResolver, cacheRecorder CloudCacheRecorder, logger *slog.Logger) *Generator {
	return &Generator{
		writer:        writer,
		store:         store,
		lister:        lister,
		resolver:      resolver,
		cacheRecorder: cacheRecorder,
		logger:        logger,
	}
}

// SetBatchCacheRecorder 注册整目录批量写入 cloud_file_cache 回调（优先级高于逐条 cacheRecorder）。
func (g *Generator) SetBatchCacheRecorder(fn CloudCacheBatchRecorder) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.batchCacheRecorder = fn
	g.mu.Unlock()
}

// Status 返回当前或最近一次 STRM 生成任务的实时进度快照。
func (g *Generator) Status() GenerateStatus {
	if g == nil {
		return GenerateStatus{}
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.status
}

func generateModeLabel(mode GenerateMode) string {
	switch mode {
	case GenerateModeOverwrite:
		return "覆写"
	case GenerateModeSyncClean:
		return "清孤儿"
	case GenerateModeDirectoryTree:
		return "目录树"
	default:
		return "增量"
	}
}

// Cancel 请求取消正在运行中的 STRM 扫描生成任务。
func (g *Generator) Cancel() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	if !g.status.Running || g.cancel == nil {
		g.mu.Unlock()
		return false
	}
	mode := g.status.Mode
	curDir := g.status.CurrentDir
	g.cancel()
	g.mu.Unlock()
	if g.logger != nil {
		g.logger.WarnContext(context.Background(), "已请求中止 STRM 扫描生成任务",
			"mode", mode, "current_dir", curDir)
	}
	return true
}

// StartAsync 在后台启动一次全量/单目录 STRM 生成任务（若已有任务在跑则返回错误）。
func (g *Generator) StartAsync(parentCtx context.Context, req GenerateRequest) (GenerateStatus, error) {
	if g == nil || g.writer == nil || g.lister == nil {
		return GenerateStatus{}, errors.New("STRM 生成器未初始化")
	}
	if len(req.Mappings) == 0 {
		return GenerateStatus{}, errors.New("缺少待扫描的云端目录映射")
	}
	mode := req.Mode
	if mode == "" {
		mode = GenerateModeIncremental
	}
	if _, err := NormalizeStrmFilterConfig(req.Filter); err != nil {
		return GenerateStatus{}, err
	}
	if _, err := NormalizeStrmDeleteFuseConfig(req.DeleteFuse); err != nil {
		return GenerateStatus{}, err
	}

	g.mu.Lock()
	if g.status.Running {
		st := g.status
		g.mu.Unlock()
		return st, errors.New("已有 STRM 生成任务正在运行中")
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(parentCtx))
	g.cancel = cancel
	g.status = GenerateStatus{
		Running:       true,
		Mode:          string(mode),
		MappingsTotal: len(req.Mappings),
		StartedAt:     time.Now(),
	}
	snap := g.status
	g.mu.Unlock()

	go func() {
		defer cancel()
		_ = g.runLoop(runCtx, req, mode)
	}()
	return snap, nil
}

// RunSync 同步执行一次 STRM 生成（便于单测与 CLI/同步调用）。
func (g *Generator) RunSync(ctx context.Context, req GenerateRequest) (GenerateStatus, error) {
	if g == nil || g.writer == nil || g.lister == nil {
		return GenerateStatus{}, errors.New("STRM 生成器未初始化")
	}
	if len(req.Mappings) == 0 {
		return GenerateStatus{}, errors.New("缺少待扫描的云端目录映射")
	}
	mode := req.Mode
	if mode == "" {
		mode = GenerateModeIncremental
	}
	if _, err := NormalizeStrmFilterConfig(req.Filter); err != nil {
		return GenerateStatus{}, err
	}
	if _, err := NormalizeStrmDeleteFuseConfig(req.DeleteFuse); err != nil {
		return GenerateStatus{}, err
	}
	g.mu.Lock()
	if g.status.Running {
		st := g.status
		g.mu.Unlock()
		return st, errors.New("已有 STRM 生成任务正在运行中")
	}
	runCtx, cancel := context.WithCancel(ctx)
	g.cancel = cancel
	g.status = GenerateStatus{
		Running:       true,
		Mode:          string(mode),
		MappingsTotal: len(req.Mappings),
		StartedAt:     time.Now(),
	}
	g.mu.Unlock()
	defer cancel()

	err := g.runLoop(runCtx, req, mode)
	return g.Status(), err
}

// cleanupOrphanedStrms 依据本轮生成的 .strm 集合清理归属映射下的孤儿 .strm；共享/嵌套 strmRoot 与 delete_fuse 规则在调用方汇总后统一处理。
func (g *Generator) cleanupOrphanedStrms(ctx context.Context, req GenerateRequest, aggByRoot map[string]*strmRootCleanAgg, orderedRoots []string, deleteFuse StrmDeleteFuseConfig) error {
	var cleanErr error
	allGenerated := make(map[string]bool)
	for _, r := range orderedRoots {
		for p := range aggByRoot[r].generated {
			allGenerated[p] = true
		}
	}
	projCloudRoot := ""
	if g.writer != nil {
		if cr := strings.TrimSpace(g.writer.Projector().CloudRoot); cr != "" {
			projCloudRoot = path.Clean("/" + strings.TrimLeft(cr, "/"))
		}
	}
	sep := string(os.PathSeparator)
	for _, r := range orderedRoots {
		agg := aggByRoot[r]
		// 若本目录或任意嵌套父/子映射发生列举错误，跳过该根目录清理以防大面积误删健康 .strm
		blockedByError := agg.hadErrors
		if !blockedByError {
			for _, other := range orderedRoots {
				if other == r || !aggByRoot[other].hadErrors {
					continue
				}
				if strings.HasPrefix(other, r+sep) || strings.HasPrefix(r, other+sep) {
					blockedByError = true
					break
				}
			}
		}
		if blockedByError {
			if g.logger != nil {
				g.logger.WarnContext(ctx, fmt.Sprintf("STRM sync_clean 因本轮存在云端目录列举/导出异常已跳过孤儿清理以防误删：%s", r),
					"strm_root", r, "reason", "skip_clean_on_list_error")
			}
			continue
		}
		// 若存在外层已清理父根且父根未跳过，则跳过内层重复遍历
		coveredByParent := false
		for _, other := range orderedRoots {
			if other != r && !aggByRoot[other].hadErrors && strings.HasPrefix(r, other+sep) {
				coveredByParent = true
				break
			}
		}
		if coveredByParent {
			continue
		}

		cleanDirs, requireStoreMatch := resolveSyncCleanScopes(r, agg.mappings, req.AllMappings, projCloudRoot)
		type syncCleanCandidate struct {
			path   string
			server string
		}
		var candidates []syncCleanCandidate
		ownedTotalStrm := 0
		for _, scanDir := range cleanDirs {
			_ = filepath.WalkDir(scanDir, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return nil
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if !strings.HasSuffix(strings.ToLower(p), ".strm") {
					return nil
				}
				if IsProtectedCompanionPath(p) {
					return nil
				}
				cleanP := filepath.Clean(p)
				if allGenerated[cleanP] {
					// 本轮已生成/已存在的归属 .strm 也计入分母，但不进入待删候选。
					ownedTotalStrm++
					return nil
				}
				owned, ownerServer := g.strmOwnerServer(ctx, cleanP, agg.mappings, requireStoreMatch)
				if !owned {
					return nil
				}
				ownedTotalStrm++
				candidates = append(candidates, syncCleanCandidate{path: cleanP, server: ownerServer})
				return nil
			})
		}
		// 跨 cleanDirs 汇总本映射归属的 .strm 总量与待删候选数后统一判定，不按单个 scanDir 分别计算。
		if len(candidates) > 0 && deleteFuse.ShouldTrip(len(candidates), ownedTotalStrm) {
			msg := deleteFuse.TripMessage(len(candidates), ownedTotalStrm)
			g.mu.Lock()
			g.status.DeleteFuseTripped = true
			g.mu.Unlock()
			ferr := errors.New(msg)
			g.recordError(ferr)
			if cleanErr == nil {
				cleanErr = ferr
			}
			if g.logger != nil {
				g.logger.WarnContext(ctx, msg, "strm_root", r,
					"candidates", len(candidates), "total_strm", ownedTotalStrm, "reason", "delete_fuse_tripped")
			}
			continue
		}
		for _, cand := range candidates {
			refreshCtx := ctx
			if cand.server != "" {
				refreshCtx = WithRefreshServer(ctx, cand.server)
			}
			if err := g.writer.SafeDeleteStrm(refreshCtx, cand.path); err == nil {
				g.mu.Lock()
				g.status.CleanedOrphans++
				g.mu.Unlock()
			} else {
				g.recordError(err)
				if cleanErr == nil {
					cleanErr = err
				}
			}
		}
	}

	return cleanErr
}

func (g *Generator) runLoop(ctx context.Context, req GenerateRequest, mode GenerateMode) error {
	modeLabel := generateModeLabel(mode)
	compiledFilter, filterErr := newCompiledStrmFilter(req.Filter)
	deleteFuse, _ := NormalizeStrmDeleteFuseConfig(req.DeleteFuse)
	if g.logger != nil {
		g.logger.InfoContext(ctx, fmt.Sprintf("开始 STRM 扫描生成任务（模式=%s，目录映射 %d 个）", modeLabel, len(req.Mappings)),
			"mode", string(mode),
			"mode_label", modeLabel,
			"mappings_total", len(req.Mappings),
		)
	}
	var firstErr error
	defer func() {
		g.mu.Lock()
		g.status.Running = false
		g.status.CurrentDir = ""
		g.status.FinishedAt = time.Now()
		g.cancel = nil
		st := g.status
		g.mu.Unlock()
		if g.logger != nil {
			elapsedMs := st.FinishedAt.Sub(st.StartedAt).Milliseconds()
			if elapsedMs < 0 {
				elapsedMs = 0
			}
			skipped := st.Unchanged + st.SkippedBDMV + st.SkippedStaging + st.SkippedFiltered
			canceled := errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded)
			attrs := []any{
				"mode", st.Mode,
				"mode_label", modeLabel,
				"mappings_total", st.MappingsTotal,
				"mappings_done", st.MappingsDone,
				"scanned_dirs", st.ScannedDirs,
				"scanned_files", st.ScannedFiles,
				"created", st.Created,
				"updated", st.Updated,
				"unchanged", st.Unchanged,
				"skipped", skipped,
				"skipped_bdmv", st.SkippedBDMV,
				"skipped_staging", st.SkippedStaging,
				"skipped_filtered", st.SkippedFiltered,
				"cleaned_orphans", st.CleanedOrphans,
				"errors", st.Errors,
				"span_ms", elapsedMs,
			}
			if st.LastError != "" {
				attrs = append(attrs, "last_error", st.LastError)
			}
			switch {
			case canceled:
				attrs = append(attrs, "canceled", true)
				g.logger.WarnContext(ctx, fmt.Sprintf("STRM 扫描生成已中止（模式=%s，耗时 %dms）：扫描文件 %d，新建 %d / 更新 %d / 跳过 %d / 清理孤儿 %d / 错误 %d",
					modeLabel, elapsedMs, st.ScannedFiles, st.Created, st.Updated, skipped, st.CleanedOrphans, st.Errors), attrs...)
			case st.Errors > 0 || firstErr != nil:
				g.logger.WarnContext(ctx, fmt.Sprintf("STRM 扫描生成完成但存在错误（模式=%s，耗时 %dms）：扫描文件 %d，新建 %d / 更新 %d / 跳过 %d / 清理孤儿 %d / 错误 %d",
					modeLabel, elapsedMs, st.ScannedFiles, st.Created, st.Updated, skipped, st.CleanedOrphans, st.Errors), attrs...)
			default:
				g.logger.InfoContext(ctx, fmt.Sprintf("STRM 扫描生成完成（模式=%s，耗时 %dms）：扫描文件 %d，新建 %d / 更新 %d / 跳过 %d / 清理孤儿 %d",
					modeLabel, elapsedMs, st.ScannedFiles, st.Created, st.Updated, skipped, st.CleanedOrphans), attrs...)
			}
		}
	}()
	if filterErr != nil {
		g.recordError(filterErr)
		return filterErr
	}
	if mode == GenerateModeDirectoryTree {
		firstErr = g.runDirectoryTree(ctx, req, compiledFilter, GenerateModeIncremental, false)
		return firstErr
	}
	// 115/光鸭映射的 incremental/overwrite/sync_clean 统一走 export_dir 目录树：
	// 导出失败时不清空/误删 .strm，也不回退逐目录 ListDir（避免 API 放大与风控）；只返回已确认条目并带错误，sync_clean 跳过清理。
	if (mode == GenerateModeIncremental || mode == GenerateModeSyncClean || mode == GenerateModeOverwrite) && g.useTreeListerForMappings(req.Mappings) {
		if g.logger != nil {
			g.logger.InfoContext(ctx, "STRM 生成改用 115 目录树导出（export_dir）+ 本地差异，避免逐目录 ListDir", "mode", string(mode))
		}
		writeMode := mode
		if writeMode == GenerateModeSyncClean {
			writeMode = GenerateModeIncremental
		}
		firstErr = g.runDirectoryTree(ctx, req, compiledFilter, writeMode, mode == GenerateModeSyncClean)
		return firstErr
	}

	aggByRoot := make(map[string]*strmRootCleanAgg)
	var orderedRoots []string

	existingByPath := g.loadExistingStrmRecords(ctx, req.Mappings)

	for _, m := range req.Mappings {
		if err := ctx.Err(); err != nil {
			firstErr = err
			g.recordError(err)
			return err
		}
		beforeErrCount := g.Status().Errors
		strmRoot, generated, hadListErr, err := g.scanSingleMapping(ctx, m, mode, req.StagingPrefixes, existingByPath, compiledFilter)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if g.Status().Errors == beforeErrCount {
				g.recordError(err)
			}
			hadListErr = true
		}
		if cleanRoot := filepath.Clean(strings.TrimSpace(strmRoot)); cleanRoot != "" && cleanRoot != "." && cleanRoot != "/" {
			agg, ok := aggByRoot[cleanRoot]
			if !ok {
				agg = &strmRootCleanAgg{
					root:      cleanRoot,
					generated: make(map[string]bool),
				}
				aggByRoot[cleanRoot] = agg
				orderedRoots = append(orderedRoots, cleanRoot)
			}
			agg.mappings = append(agg.mappings, m)
			for p := range generated {
				agg.generated[p] = true
			}
			if hadListErr {
				agg.hadErrors = true
			}
		}
		g.mu.Lock()
		g.status.MappingsDone++
		g.mu.Unlock()
	}

	// sync_clean 模式：先跨映射汇总（处理共用与嵌套 strmRoot），仅在零列举/解析错误且未取消时安全清理孤儿 .strm。
	// BUG-098：当多个映射共用同一 strmRoot 而本轮仅扫描其中单目录/子集时，严禁把同根下其他映射的 .strm 误判为孤儿删除！
	if mode == GenerateModeSyncClean && ctx.Err() == nil && len(orderedRoots) > 0 {
		if cerr := g.cleanupOrphanedStrms(ctx, req, aggByRoot, orderedRoots, deleteFuse); cerr != nil && firstErr == nil {
			firstErr = cerr
		}
	}
	if firstErr == nil {
		g.mu.RLock()
		errCount := g.status.Errors
		lastErr := g.status.LastError
		g.mu.RUnlock()
		if errCount > 0 {
			if lastErr != "" {
				firstErr = fmt.Errorf("STRM 生成存在 %d 个错误（最近错误: %s）", errCount, lastErr)
			} else {
				firstErr = fmt.Errorf("STRM 生成存在 %d 个错误", errCount)
			}
		}
	}
	return firstErr
}

func normSyncCloudDir(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if s == "" {
		return "/"
	}
	return path.Clean("/" + strings.TrimLeft(s, "/"))
}

func normSyncSlug(raw string) string {
	// GD-43：统一委托 canonicalSyncStorageSlug 收敛 GoogleDrive/gd/google_drive 等别名，防止 sync_clean 孤儿归属核验失配
	s := canonicalSyncStorageSlug(raw)
	if s == "" {
		return "u115"
	}
	return s
}

func mappingNamespaceSubdir(strmRoot, cloudDir, projCloudRoot string) string {
	cDir := normSyncCloudDir(cloudDir)
	if cDir == "/" {
		return ""
	}
	if projCloudRoot != "" && strings.EqualFold(cDir, projCloudRoot) {
		return ""
	}
	relSub := strings.TrimLeft(cDir, "/")
	if projCloudRoot != "" && projCloudRoot != "/" && strings.HasPrefix(strings.ToLower(cDir), strings.ToLower(projCloudRoot)+"/") {
		relSub = strings.TrimLeft(cDir[len(projCloudRoot):], "/")
	}
	if relSub == "" {
		return ""
	}
	cleanRootSlash := filepath.ToSlash(filepath.Clean(strmRoot))
	if strings.EqualFold(cleanRootSlash, "/"+relSub) || strings.HasSuffix(strings.ToLower(cleanRootSlash), "/"+strings.ToLower(relSub)) {
		return ""
	}
	return filepath.Join(filepath.Clean(strmRoot), filepath.FromSlash(relSub))
}

// resolveSyncCleanScopes 计算共享或独占 strmRoot 的安全清理范围，防止单目录 sync_clean 误删同根下其他映射的 .strm。
func resolveSyncCleanScopes(strmRoot string, scannedMappings, allMappings []SyncMapping, projCloudRoot string) (cleanDirs []string, requireStoreMatch bool) {
	cleanRoot := filepath.Clean(strmRoot)
	scannedKeys := make(map[string]bool, len(scannedMappings))
	for _, m := range scannedMappings {
		scannedKeys[normSyncSlug(m.StorageSlug)+":"+strings.ToLower(normSyncCloudDir(m.CloudDir))] = true
	}

	hasUnscannedSibling := false
	for _, m := range allMappings {
		if !m.Enabled || strings.TrimSpace(m.CloudDir) == "" {
			continue
		}
		mRoot := filepath.Clean(strings.TrimSpace(m.StrmDir))
		if mRoot == "" || mRoot == "." {
			continue
		}
		if !strings.EqualFold(mRoot, cleanRoot) && !domain.PathSameOrUnder(mRoot, cleanRoot) {
			continue
		}
		key := normSyncSlug(m.StorageSlug) + ":" + strings.ToLower(normSyncCloudDir(m.CloudDir))
		if !scannedKeys[key] {
			hasUnscannedSibling = true
			break
		}
	}

	// 检查每个已扫描映射是否在共享根下对应独立的子目录命名空间（如 sharedRoot/A 对应 CloudDir=/A）
	var nsDirs []string
	nsSeen := make(map[string]bool)
	allHaveExistingNS := len(scannedMappings) > 0
	for _, m := range scannedMappings {
		ns := mappingNamespaceSubdir(cleanRoot, m.CloudDir, projCloudRoot)
		if ns == "" {
			allHaveExistingNS = false
			continue
		}
		if fi, err := os.Stat(ns); err == nil && fi.IsDir() {
			cleanNS := filepath.Clean(ns)
			if !nsSeen[cleanNS] {
				nsSeen[cleanNS] = true
				nsDirs = append(nsDirs, cleanNS)
			}
		} else {
			allHaveExistingNS = false
		}
	}
	if allHaveExistingNS && len(nsDirs) > 0 {
		return nsDirs, false
	}
	if hasUnscannedSibling {
		if len(nsDirs) > 0 {
			return nsDirs, false
		}
		// 共享根存在未扫描的兄弟映射且无独立子目录隔离：仅允许清理数据库明确归属本轮扫描映射的记录
		return []string{cleanRoot}, true
	}
	return []string{cleanRoot}, false
}

func (g *Generator) isStrmOwnedByMappings(ctx context.Context, strmPath string, mappings []SyncMapping, requireStoreMatch bool) bool {
	owned, _ := g.strmOwnerServer(ctx, strmPath, mappings, requireStoreMatch)
	return owned
}

// strmOwnerServer 在判断 .strm 是否归属本轮映射的同时返回其归属映射的 EmbyServer，
// 供 sync_clean 删除后的局部刷新只发给该路径实际所属的媒体服（strm_only 服务器也可），避免广播到无关媒体服。
func (g *Generator) strmOwnerServer(ctx context.Context, strmPath string, mappings []SyncMapping, requireStoreMatch bool) (bool, string) {
	if g.store == nil {
		return !requireStoreMatch, ""
	}
	rec, err := g.store.GetStrmByPath(ctx, strmPath)
	if err != nil || rec == nil {
		return !requireStoreMatch, ""
	}
	recSlug := normSyncSlug(rec.StorageSlug)
	recCloud := normSyncCloudDir(rec.CloudPath)
	for _, m := range mappings {
		if normSyncSlug(m.StorageSlug) != recSlug {
			continue
		}
		mCloud := normSyncCloudDir(m.CloudDir)
		if mCloud == "/" || strings.EqualFold(recCloud, mCloud) || strings.HasPrefix(strings.ToLower(recCloud), strings.ToLower(mCloud)+"/") {
			return true, strings.TrimSpace(m.EmbyServer)
		}
	}
	return false, ""
}

func (g *Generator) recordError(err error) {
	if err == nil {
		return
	}
	g.mu.Lock()
	g.status.Errors++
	errCount := g.status.Errors
	curDir := g.status.CurrentDir
	g.status.LastError = err.Error()
	g.mu.Unlock()
	if g.logger != nil && errCount <= 5 && !errors.Is(err, context.Canceled) {
		g.logger.WarnContext(context.Background(), fmt.Sprintf("STRM 扫描生成单步异常：%s", err.Error()),
			"current_dir", curDir, "error_seq", errCount, "error", err.Error())
	}
}

type strmRecordBatchUpserter interface {
	UpsertStrmRecordsBatch(ctx context.Context, recs []*domain.StrmRecord) error
}

type strmRecordBatchUpserterWithEvicted interface {
	UpsertStrmRecordsBatchReturningEvicted(ctx context.Context, recs []*domain.StrmRecord) ([]string, error)
}

type strmScopedRecordLoader interface {
	LoadStrmRecordsByPathPrefixes(ctx context.Context, pathPrefixes []string) (map[string]*domain.StrmRecord, error)
}

type strmRecordLoader interface {
	LoadAllStrmRecords(ctx context.Context) ([]domain.StrmRecord, error)
}

func collapseStrmRootPrefixes(roots []string) []string {
	if len(roots) == 0 {
		return nil
	}
	normed := make([]string, 0, len(roots))
	for _, raw := range roots {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
			continue
		}
		clean := filepath.Clean(trimmed)
		if clean == "" || clean == "." || clean == "/" || clean == `\` || clean == filepath.Dir(clean) {
			continue
		}
		normed = append(normed, clean)
	}
	if len(normed) == 0 {
		return nil
	}
	slices.SortFunc(normed, func(a, b string) int {
		if c := cmp.Compare(len(a), len(b)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	sep := string(filepath.Separator)
	kept := make([]string, 0, len(normed))
	for _, r := range normed {
		covered := false
		for _, exist := range kept {
			if r == exist || strings.HasPrefix(r, exist+sep) {
				covered = true
				break
			}
		}
		if !covered {
			kept = append(kept, r)
		}
	}
	return kept
}

func (g *Generator) collectPreloadRoots(mappings []SyncMapping) []string {
	var defaultRoot string
	if g != nil && g.writer != nil {
		defaultRoot = strings.TrimSpace(g.writer.Projector().StrmRoot)
	}
	rawRoots := make([]string, 0, len(mappings))
	for _, m := range mappings {
		if !m.Enabled {
			continue
		}
		strmRoot := strings.TrimSpace(m.StrmDir)
		if strmRoot == "" {
			strmRoot = defaultRoot
		}
		if strmRoot == "" {
			continue
		}
		rawRoots = append(rawRoots, strmRoot)
	}
	return collapseStrmRootPrefixes(rawRoots)
}

type strmMediaInfoPendingBatcher interface {
	EnsurePendingStrmMediaInfoBatch(ctx context.Context, items []*domain.StrmMediaInfo) error
}

func strmRecordMatches(existing, want *domain.StrmRecord) bool {
	if existing == nil || want == nil {
		return false
	}
	if existing.MediaRelPath != want.MediaRelPath ||
		existing.StorageSlug != want.StorageSlug ||
		existing.RemoteFileID != want.RemoteFileID ||
		existing.PickCode != want.PickCode ||
		existing.ShareCode != want.ShareCode ||
		existing.ShareReceiveCode != want.ShareReceiveCode ||
		existing.CloudPath != want.CloudPath ||
		existing.FileSize != want.FileSize ||
		existing.SHA1 != want.SHA1 ||
		existing.CloudUploaded != want.CloudUploaded {
		return false
	}
	if want.Source != "" && want.Source != "full_scan" && existing.Source != want.Source {
		return false
	}
	if existing.Source == "" && want.Source != "" {
		return false
	}
	if want.TransferID != nil {
		if existing.TransferID == nil || *existing.TransferID != *want.TransferID {
			return false
		}
	}
	return true
}

// loadExistingStrmRecords 按本轮映射的 STRM 根目录预加载已有 strm_record，供 pick_code 继承与变更判定使用。
func (g *Generator) loadExistingStrmRecords(ctx context.Context, mappings []SyncMapping) map[string]*domain.StrmRecord {
	var existingByPath map[string]*domain.StrmRecord
	if scopedLoader, ok := any(g.store).(strmScopedRecordLoader); ok {
		preloadRoots := g.collectPreloadRoots(mappings)
		if len(preloadRoots) == 0 {
			existingByPath = make(map[string]*domain.StrmRecord)
		} else if recs, lerr := scopedLoader.LoadStrmRecordsByPathPrefixes(ctx, preloadRoots); lerr == nil {
			existingByPath = recs
		}
	} else if loader, ok := any(g.store).(strmRecordLoader); ok {
		if recs, lerr := loader.LoadAllStrmRecords(ctx); lerr == nil {
			existingByPath = make(map[string]*domain.StrmRecord, len(recs))
			for i := range recs {
				if recs[i].StrmPath != "" {
					existingByPath[filepath.Clean(recs[i].StrmPath)] = &recs[i]
				}
			}
		}
	}
	return existingByPath
}

func (g *Generator) scanSingleMapping(ctx context.Context, m SyncMapping, mode GenerateMode, stagingPrefixes []string, existingByPath map[string]*domain.StrmRecord, filter *compiledStrmFilter) (string, map[string]bool, bool, error) {
	if server := strings.TrimSpace(m.EmbyServer); server != "" {
		ctx = WithRefreshServer(ctx, server)
	}
	slug := strings.TrimSpace(m.StorageSlug)
	if slug == "" {
		slug = "u115"
	}
	cloudRoot := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(m.CloudDir), "/"))
	strmRoot := strings.TrimSpace(m.StrmDir)
	if strmRoot == "" {
		strmRoot = g.writer.Projector().StrmRoot
	}
	if strmRoot == "" {
		return "", nil, true, errors.New("缺少本地 STRM 输出目录")
	}
	cleanRoot, rootErr := g.writer.ValidateTargetDir(strmRoot)
	if rootErr != nil {
		return "", nil, true, rootErr
	}
	strmRoot = cleanRoot
	if IsStagingCloudPath(cloudRoot, stagingPrefixes) {
		g.mu.Lock()
		g.status.SkippedStaging++
		g.mu.Unlock()
		return strmRoot, nil, false, nil
	}

	rootCID := "0"
	if cloudRoot != "/" && g.resolver != nil {
		cid, err := g.resolver(ctx, slug, cloudRoot)
		if err != nil {
			return strmRoot, nil, true, fmt.Errorf("解析云端目录失败(%s): %w", cloudRoot, err)
		}
		if cid != "" {
			rootCID = cid
		}
	}

	type dirTask struct {
		cid       string
		cloudPath string
	}
	queue := []dirTask{{cid: rootCID, cloudPath: cloudRoot}}
	generatedStrms := make(map[string]bool)
	proj := g.writer.Projector()
	hadListErr := false
	var firstMappingErr error
	recordMappingErr := func(err error) {
		if err == nil {
			return
		}
		if firstMappingErr == nil {
			firstMappingErr = err
		}
		g.recordError(err)
	}

	strmBatcher, canBatchStrm := any(g.store).(strmRecordBatchUpserter)
	strmBatcherEvicted, canBatchStrmEvicted := any(g.store).(strmRecordBatchUpserterWithEvicted)
	miBatcher, canBatchMI := any(g.store).(strmMediaInfoPendingBatcher)
	const dbFlushBatch = 500
	type pendingStrmItem struct {
		rec     *domain.StrmRecord
		content string
		notify  bool
	}
	pendingStrms := make([]pendingStrmItem, 0, dbFlushBatch)
	pendingCommitPaths := make([]string, 0, dbFlushBatch)
	pendingMIs := make([]*domain.StrmMediaInfo, 0, dbFlushBatch)
	defer func() {
		for _, p := range pendingCommitPaths {
			g.writer.UnmarkPendingCommit(p)
		}
	}()
	flushDBBatches := func() {
		if len(pendingStrms) == 0 && len(pendingMIs) == 0 && len(pendingCommitPaths) == 0 {
			return
		}
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()

		var (
			liveNotifies    []*domain.StrmRecord
			evictedOldPaths []string
			dbOK            = true
		)
		// H20-R06-03：在 Writer.WithCommitLock 保护下原子校验待提交 .strm 在磁盘上仍然存活且内容未被并发 LifeEvent 替换，
		// 过滤已失效的旧批次条目防止复活已删行或覆盖并发迁移新行；同时收集事务内按 remote_file_id 淘汰的旧路径供锁外安全清理磁盘孤儿。
		g.writer.WithCommitLock(func() {
			if len(pendingStrms) > 0 && (canBatchStrm || canBatchStrmEvicted) {
				liveRecs := make([]*domain.StrmRecord, 0, len(pendingStrms))
				liveByPath := make(map[string]struct{}, len(pendingStrms))
				for _, item := range pendingStrms {
					if item.rec == nil || strings.TrimSpace(item.rec.StrmPath) == "" {
						continue
					}
					cleanP := filepath.Clean(item.rec.StrmPath)
					diskBytes, rerr := os.ReadFile(cleanP)
					if rerr != nil {
						// 磁盘文件已被并发删除/移动，跳过旧扫描快照，严禁复活已删行或覆盖新迁移行
						continue
					}
					if item.content != "" && !bytes.Equal(diskBytes, []byte(item.content)) {
						// 磁盘文件已被并发写入新内容，跳过旧扫描快照
						continue
					}
					liveRecs = append(liveRecs, item.rec)
					liveByPath[cleanP] = struct{}{}
					if item.notify {
						liveNotifies = append(liveNotifies, item.rec)
					}
				}
				pendingStrms = pendingStrms[:0]

				if len(liveRecs) > 0 {
					var err error
					if canBatchStrmEvicted {
						evictedOldPaths, err = strmBatcherEvicted.UpsertStrmRecordsBatchReturningEvicted(flushCtx, liveRecs)
					} else {
						err = strmBatcher.UpsertStrmRecordsBatch(flushCtx, liveRecs)
					}
					if err != nil {
						recordMappingErr(fmt.Errorf("批量写入 STRM 索引失败: %w", err))
						dbOK = false
					} else if existingByPath != nil {
						for _, evPath := range evictedOldPaths {
							delete(existingByPath, filepath.Clean(evPath))
						}
						for _, rec := range liveRecs {
							cp := *rec
							existingByPath[filepath.Clean(rec.StrmPath)] = &cp
						}
					}
					if len(evictedOldPaths) > 0 {
						filtered := evictedOldPaths[:0]
						for _, evPath := range evictedOldPaths {
							cleanEv := filepath.Clean(strings.TrimSpace(evPath))
							if cleanEv == "" || cleanEv == "." {
								continue
							}
							if _, isLive := liveByPath[cleanEv]; isLive {
								continue
							}
							filtered = append(filtered, cleanEv)
						}
						evictedOldPaths = filtered
					}
				}
			}
			for _, p := range pendingCommitPaths {
				g.writer.UnmarkPendingCommit(p)
			}
			pendingCommitPaths = pendingCommitPaths[:0]
		})

		// 锁外清理因云端重命名/移动在批量事务中被淘汰 DB 行的旧磁盘 .strm（通过 SafeDeleteOrphanStrm 实时复核无 DB 记录，绝不误删并发新写）
		if dbOK && len(evictedOldPaths) > 0 {
			for _, oldPath := range evictedOldPaths {
				if _, derr := g.writer.SafeDeleteOrphanStrm(flushCtx, oldPath, nil); derr != nil && !os.IsNotExist(derr) && g.logger != nil {
					g.logger.WarnContext(flushCtx, "批量 STRM 扫描收敛旧路径磁盘 .strm 失败",
						"old_strm_path", oldPath, "error", derr.Error())
				}
			}
		}

		if len(pendingMIs) > 0 && canBatchMI {
			if err := miBatcher.EnsurePendingStrmMediaInfoBatch(flushCtx, pendingMIs); err != nil {
				recordMappingErr(fmt.Errorf("批量写入待探测媒体信息失败: %w", err))
			}
			pendingMIs = pendingMIs[:0]
		}
		if len(liveNotifies) > 0 && dbOK {
			for _, rec := range liveNotifies {
				g.writer.NotifyWritten(flushCtx, rec, "")
			}
		}
	}

	g.mu.RLock()
	batchCacheRec := g.batchCacheRecorder
	singleCacheRec := g.cacheRecorder
	g.mu.RUnlock()

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			flushDBBatches()
			return strmRoot, generatedStrms, true, err
		}
		cur := queue[0]
		queue = queue[1:]

		if cur.cloudPath != cloudRoot && IsStagingCloudPath(cur.cloudPath, stagingPrefixes) {
			g.mu.Lock()
			g.status.SkippedStaging++
			g.mu.Unlock()
			continue
		}

		g.mu.Lock()
		g.status.CurrentDir = cur.cloudPath
		g.status.ScannedDirs++
		g.mu.Unlock()

		children, err := g.lister(ctx, slug, cur.cid, cur.cloudPath)
		if err != nil {
			hadListErr = true
			recordMappingErr(fmt.Errorf("列举云端目录失败(%s): %w", cur.cloudPath, err))
			continue
		}

		// 检查当前目录是否为蓝光 BDMV 原盘根目录（直接包含 BDMV 子目录）
		var bdmvEntry *CloudEntry
		for i := range children {
			ch := &children[i]
			if ch.Path == "" {
				ch.Path = path.Join(cur.cloudPath, ch.Name)
			}
			if ch.IsDir && strings.EqualFold(ch.Name, "BDMV") {
				bdmvEntry = ch
			}
		}
		if batchCacheRec != nil && len(children) > 0 {
			batchCacheRec(ctx, slug, children)
		} else if singleCacheRec != nil {
			for i := range children {
				singleCacheRec(ctx, slug, children[i])
			}
		}

		if bdmvEntry != nil {
			// BDMV 原盘目录保护：始终跳过 BDMV 文件夹，绝不把 BDMV/STREAM/ 下的零碎 .m2ts 拆成 STRM
			g.mu.Lock()
			g.status.SkippedBDMV++
			g.mu.Unlock()
			continue
		}

		for _, ch := range children {
			if ch.IsDir {
				if strings.HasPrefix(ch.Name, ".") {
					continue
				}
				queue = append(queue, dirTask{cid: ch.FileID, cloudPath: ch.Path})
				continue
			}
			g.mu.Lock()
			g.status.ScannedFiles++
			g.mu.Unlock()

			if strings.HasPrefix(ch.Name, ".") || !IsSupportedStrmVideoExt(ch.Name) {
				continue
			}
			if !filter.allow(ch.Name, ch.Path, ch.Size) {
				g.mu.Lock()
				g.status.SkippedFiltered++
				g.mu.Unlock()
				continue
			}
			strmOut, strmContent, strmRec, notifyRec, miPending, werr := g.writeEntryStrmBatched(ctx, slug, ch, cloudRoot, strmRoot, proj, mode, "", canBatchStrm || canBatchStrmEvicted, canBatchMI, existingByPath)
			if werr != nil {
				recordMappingErr(werr)
				continue
			}
			generatedStrms[filepath.Clean(strmOut)] = true
			if strmRec != nil {
				pendingStrms = append(pendingStrms, pendingStrmItem{
					rec:     strmRec,
					content: strmContent,
					notify:  notifyRec != nil,
				})
				pendingCommitPaths = append(pendingCommitPaths, strmOut)
			} else if canBatchStrm || canBatchStrmEvicted {
				g.writer.UnmarkPendingCommit(strmOut)
			}
			if miPending != nil {
				pendingMIs = append(pendingMIs, miPending)
			}
			if len(pendingStrms) >= dbFlushBatch || len(pendingMIs) >= dbFlushBatch {
				flushDBBatches()
			}
		}
	}
	flushDBBatches()

	return strmRoot, generatedStrms, hadListErr, firstMappingErr
}

func (g *Generator) writeEntryStrm(
	ctx context.Context,
	slug string,
	ch CloudEntry,
	cloudRoot, strmRoot string,
	proj domain.PathProjector,
	mode GenerateMode,
	overrideSubRel string,
) (string, error) {
	out, _, _, _, _, err := g.writeEntryStrmBatched(ctx, slug, ch, cloudRoot, strmRoot, proj, mode, overrideSubRel, false, false, nil)
	return out, err
}

func (g *Generator) writeEntryStrmBatched(
	ctx context.Context,
	slug string,
	ch CloudEntry,
	cloudRoot, strmRoot string,
	proj domain.PathProjector,
	mode GenerateMode,
	overrideSubRel string,
	batchStrm bool,
	batchMI bool,
	existingByPath map[string]*domain.StrmRecord,
) (string, string, *domain.StrmRecord, *domain.StrmRecord, *domain.StrmMediaInfo, error) {
	subRel := overrideSubRel
	if subRel == "" {
		var okPrefix bool
		subRel, okPrefix = stripCloudRootPrefix(ch.Path, cloudRoot)
		if !okPrefix {
			return "", "", nil, nil, nil, fmt.Errorf("strm: 云端路径 %q 不在映射目录 %q 边界内", ch.Path, cloudRoot)
		}
	}
	subMediaRel, err := domain.NewMediaRelPath(subRel)
	if err != nil {
		return "", "", nil, nil, nil, err
	}
	// MediaRelPath 始终对齐当前映射剥离出的 subMediaRel（与 targetStrm 相对 strmRoot 口径 100% 一致），
	// 防止多云不同 cloud_dir 场景下被全局 Projector.CloudRoot（首条映射）跨映射截断。
	mediaRel := subMediaRel
	cleanRoot, rootErr := g.writer.ValidateTargetDir(strmRoot)
	if rootErr != nil {
		return "", "", nil, nil, nil, rootErr
	}
	strmRoot = cleanRoot
	targetStrm := filepath.Join(strmRoot, filepath.FromSlash(subMediaRel.WithStrmExt().String()))
	validTarget, tErr := domain.ValidatePathStrictlyUnderRoots(targetStrm, strmRoot)
	if tErr != nil {
		return "", "", nil, nil, nil, fmt.Errorf("strm: 生成目标路径越界 %q: %w", targetStrm, tErr)
	}
	if _, verr := g.writer.ValidateTargetPath(validTarget); verr != nil {
		return "", "", nil, nil, nil, verr
	}
	targetStrm = validTarget
	// 目录树/列表缓存不返回 pick_code 时，按同一目标 STRM 路径继承已有记录的 pick_code，
	// 避免把现有 /redirect/p/<pick> 重写成 /redirect/f/<file_id> 或清空库里的 pick_code。
	if strings.TrimSpace(ch.PickCode) == "" && existingByPath != nil {
		if prev := existingByPath[filepath.Clean(targetStrm)]; prev != nil {
			prevFID := strings.TrimSpace(prev.RemoteFileID)
			if prevFID == "" || prevFID == strings.TrimSpace(ch.FileID) {
				ch.PickCode = strings.TrimSpace(prev.PickCode)
			}
		}
	}
	_, existedBefore := os.Stat(targetStrm)

	if batchStrm {
		g.writer.MarkPendingCommit(targetStrm)
	}
	res, err := g.writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath:   mediaRel,
		TargetStrmPath: targetStrm,
		StorageSlug:    slug,
		RemoteFileID:   ch.FileID,
		PickCode:       ch.PickCode,
		CloudPath:      ch.Path,
		FileSize:       ch.Size,
		SHA1:           ch.SHA1,
		Source:         "full_scan",
		CloudUploaded:  true,
		ForceOverwrite: mode == GenerateModeOverwrite,
		SkipFsync:      true,
		SkipDBWrite:    batchStrm,
	})
	if err != nil {
		if batchStrm {
			g.writer.UnmarkPendingCommit(targetStrm)
		}
		return "", "", nil, nil, nil, err
	}

	g.mu.Lock()
	if res.Unchanged {
		g.status.Unchanged++
	} else if os.IsNotExist(existedBefore) {
		g.status.Created++
	} else {
		g.status.Updated++
	}
	g.mu.Unlock()

	var pendingRec *domain.StrmRecord
	var notifyRec *domain.StrmRecord
	if batchStrm {
		if !res.Unchanged || existingByPath == nil || !strmRecordMatches(existingByPath[filepath.Clean(res.StrmPath)], res.Record) {
			pendingRec = res.Record
		}
		if !res.Unchanged {
			notifyRec = res.Record
		}
	}

	// 若尚未存在 ready MediaInfo 缓存，标记 pending 待 P2 后台探测队列补全；
	// H20-R06-07：同 media_key 且 file_size/pick_code 未变更的确定性 failed 记录严禁重置回 pending，避免持续浪费云盘 QPS。
	var pendingMI *domain.StrmMediaInfo
	if g.store != nil {
		mediaKey := MediaKeyForRecord(&domain.StrmRecord{
			StorageSlug:  slug,
			PickCode:     ch.PickCode,
			RemoteFileID: ch.FileID,
			CloudPath:    ch.Path,
			MediaRelPath: mediaRel.String(),
		})
		mi := &domain.StrmMediaInfo{
			StorageSlug:  slug,
			MediaKey:     mediaKey,
			MediaRelPath: mediaRel.String(),
			PickCode:     ch.PickCode,
			FileSize:     ch.Size,
			ProbedSource: "cloud_head",
			ProbeStatus:  "pending",
			UpdatedAt:    time.Now(),
		}
		if batchMI {
			pendingMI = mi
		} else {
			existingMI, _ := g.store.GetStrmMediaInfo(ctx, slug, mediaKey)
			if existingMI == nil {
				_ = g.store.UpsertStrmMediaInfo(ctx, mi)
			} else if existingMI.ProbeStatus == "failed" {
				if existingMI.FileSize != mi.FileSize || existingMI.PickCode != mi.PickCode {
					_ = g.store.UpsertStrmMediaInfo(ctx, mi)
				}
			} else if existingMI.ProbeStatus != "ready" &&
				(existingMI.ProbeStatus != "pending" ||
					existingMI.MediaRelPath != mi.MediaRelPath ||
					existingMI.PickCode != mi.PickCode ||
					existingMI.FileSize != mi.FileSize ||
					existingMI.ProbedSource != mi.ProbedSource) {
				_ = g.store.UpsertStrmMediaInfo(ctx, mi)
			}
		}
	}
	return res.StrmPath, res.Content, pendingRec, notifyRec, pendingMI, nil
}
