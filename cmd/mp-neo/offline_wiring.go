package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

const (
	offlineTransferMaxRetries  = 3
	maxOfflineDirExpandDepth   = 12
	maxOfflineDirExpandFiles   = 2000
	offlineTransferStorageSlug = "u115"
)

var offlineTransferInFlight sync.Map

func acquireOfflineTransferInFlight(key string) bool {
	_, loaded := offlineTransferInFlight.LoadOrStore(key, struct{}{})
	return !loaded
}

func releaseOfflineTransferInFlight(key string) {
	offlineTransferInFlight.Delete(key)
}

func offlineRetryBackoff(retries int) time.Duration {
	switch {
	case retries <= 0:
		return 0
	case retries == 1:
		return 5 * time.Minute
	default:
		return 15 * time.Minute
	}
}

func parseOfflineAnyInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	default:
		return 0
	}
}

func isCloud115GuardError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, cloud115.ErrCloudGuardFrozen) || errors.Is(err, cloud115.ErrCloudGuardTripped) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "风控") ||
		strings.Contains(low, "冷却") ||
		strings.Contains(low, "熔断") ||
		strings.Contains(low, "rate limit") ||
		strings.Contains(low, "40140125")
}

type offlineSyncJobDeps struct {
	Transfer        transferJobDeps
	Cloud115        *cloud115.Client
	StagingPrefixes func() []string
	Now             func() time.Time
	Logger          interface {
		DebugContext(context.Context, string, ...any)
		InfoContext(context.Context, string, ...any)
		WarnContext(context.Context, string, ...any)
	}
}

func (d offlineSyncJobDeps) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d offlineSyncJobDeps) stagingPrefixes() []string {
	if d.StagingPrefixes != nil {
		return d.StagingPrefixes()
	}
	return append([]string(nil), api.DefaultStagingPrefixes...)
}

// runCloud115OfflineSyncJob 执行低频按需 115 离线进度轮询与云端整理闭环。
// 四层零风控短路护栏：
// 1. 115 客户端未就绪或未配置 OpenAPI 凭证 -> 0 API 调用；
// 2. 本地无 transfer_state='pending' 活跃任务 -> 0 API 调用；
// 3. 115 风控守卫处于冷却/熔断状态 -> 0 API 调用安静暂缓；
// 4. 全部活跃任务均已完成且处于整理重试退避期内 -> 0 API 调用安静暂缓。
func runCloud115OfflineSyncJob(ctx context.Context, deps offlineSyncJobDeps, _ scheduler.ProgressReporter) error {
	if !api.IsCloudSuiteEnabled(ctx, deps.Transfer.DB) {
		scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
			Changed: false,
			Summary: "云盘与 STRM 链路总开关已关闭，已跳过离线巡检",
		})
		return nil
	}
	if deps.Cloud115 == nil || deps.Transfer.DB == nil || !deps.Cloud115.HasOpenAPIChannel() || deps.Cloud115.IsOpenAPIDisabled() {
		summary := "115 OpenAPI 未就绪，已跳过离线巡检"
		if deps.Cloud115 != nil && deps.Cloud115.IsOpenAPIDisabled() {
			summary = "115 当前为仅 Cookie 模式（已禁用 OpenAPI），已跳过离线巡检"
		}
		scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
			Changed: false,
			Summary: summary,
		})
		return nil
	}

	pendingRows, err := deps.Transfer.DB.ListOfflineTaskTracksByState(ctx, offlineTransferStorageSlug, []string{"pending"}, 200)
	if err != nil {
		return err
	}
	if len(pendingRows) == 0 {
		scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
			Changed: false,
			Summary: "无活跃 115 离线任务，已跳过（0 API 调用）",
		})
		return nil
	}

	if cooling, until, reason := checkTransferCloudGuard(deps.Transfer); cooling {
		if deps.Logger != nil {
			deps.Logger.InfoContext(ctx, "115 风控冷却中，暂缓离线巡检与整理",
				"until", until.Format(time.RFC3339), "reason", reason, "active_count", len(pendingRows))
		}
		scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
			Changed: false,
			Summary: fmt.Sprintf("115 风控冷却中，暂缓 %d 个活跃离线任务巡检", len(pendingRows)),
		})
		return nil
	}

	now := deps.now()
	needPoll := false
	for _, r := range pendingRows {
		st, _ := strconv.Atoi(strings.TrimSpace(r.Status))
		if st != 2 {
			needPoll = true
			break
		}
		if r.Retries <= 0 || !now.Before(r.UpdatedAt.UTC().Add(offlineRetryBackoff(r.Retries))) {
			needPoll = true
			break
		}
	}
	if !needPoll {
		scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
			Changed: false,
			Summary: fmt.Sprintf("全部 %d 个已完成离线任务处于整理退避期，本次跳过（0 API 调用）", len(pendingRows)),
		})
		return nil
	}

	readyTasks, err := deps.Cloud115.PollOfflineTasks(ctx)
	if err != nil {
		if isCloud115GuardError(err) {
			if deps.Logger != nil {
				deps.Logger.InfoContext(ctx, "115 离线轮询命中风控冷却，安静暂缓待恢复后重试", "error", err.Error())
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: false,
				Summary: "115 离线轮询触发风控冷却，已安静暂缓",
			})
			return nil
		}
		return err
	}

	var (
		transferred int
		skipped     int
		failed      int
		deferred    int
	)
	for _, rec := range readyTasks {
		if ctx.Err() != nil {
			break
		}
		if cooling, _, _ := checkTransferCloudGuard(deps.Transfer); cooling {
			deferred++
			break
		}
		if rec.Retries >= offlineTransferMaxRetries {
			_, _ = deps.Cloud115.UpdateOfflineTaskState(ctx, rec.InfoHash, "failed",
				firstNonEmptyWiring(rec.LastError, fmt.Sprintf("离线整理已达最大重试次数（%d 次）", offlineTransferMaxRetries)), false)
			failed++
			continue
		}
		if rec.Retries > 0 && !rec.UpdatedAt.IsZero() && now.Before(rec.UpdatedAt.UTC().Add(offlineRetryBackoff(rec.Retries))) {
			deferred++
			continue
		}

		outcome := processCompletedOfflineTask(ctx, deps, rec)
		switch outcome {
		case "transferred":
			transferred++
		case "skipped":
			skipped++
		case "failed":
			failed++
		default:
			deferred++
		}
	}

	changed := transferred > 0 || skipped > 0 || failed > 0
	summary := fmt.Sprintf("已巡检 %d 个活跃离线任务，无待整理完成项", len(pendingRows))
	if len(readyTasks) > 0 {
		summary = fmt.Sprintf("离线巡检完成：入库 %d / 跳过 %d / 失败 %d / 暂缓 %d", transferred, skipped, failed, deferred)
	}
	scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
		Changed: changed,
		Summary: summary,
		Metrics: map[string]any{
			"active":      len(pendingRows),
			"ready":       len(readyTasks),
			"transferred": transferred,
			"skipped":     skipped,
			"failed":      failed,
			"deferred":    deferred,
		},
	})
	return nil
}

// isOfflineAutoTransferMonitorType 判定目录规则是否允许作为 115 离线自动整理目标。
// 排除显式禁用（disabled/off/none）与仅手动整理（manual）。
func isOfflineAutoTransferMonitorType(monitorType string) bool {
	switch domain.NormalizeMonitorType(monitorType) {
	case "disabled", "off", "none", "manual":
		return false
	default:
		return true
	}
}

func isCloud115DestRuleEntry(m map[string]any, stagingPrefixes []string) (destRoot string, ok bool) {
	if en, exists := m["enabled"]; exists {
		if b, isB := en.(bool); isB && !b {
			return "", false
		}
	}
	if !isOfflineAutoTransferMonitorType(firstMapString(m, "monitor_type")) {
		return "", false
	}
	destStorage := normalizeCloudStorageSlug(firstMapString(m, "library_storage", "dir_dest_storage"))
	if destStorage != offlineTransferStorageSlug {
		return "", false
	}
	libPath := strings.TrimSpace(firstMapString(m, "library_path", "dir_dest_path"))
	if libPath == "" {
		return "", false
	}
	normLib := normalizeWiringCloudPath(libPath)
	if normLib == "" || normLib == "/" || strm.IsStagingCloudPath(normLib, stagingPrefixes) {
		return "", false
	}
	return normLib, true
}

// hasAnyCloud115AutoTransferRule 检查系统是否配置了至少一条有效的 library_storage=="u115" 自动整理目标规则。
func hasAnyCloud115AutoTransferRule(ctx context.Context, database *db.DB, stagingPrefixes []string) bool {
	if database == nil {
		return false
	}
	raw, ok, err := database.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return false
	}
	arr, ok := raw.([]any)
	if !ok {
		return false
	}
	for _, item := range arr {
		m, isMap := item.(map[string]any)
		if !isMap {
			continue
		}
		if _, valid := isCloud115DestRuleEntry(m, stagingPrefixes); valid {
			return true
		}
	}
	return false
}

// resolveCloud115OfflineDirectoryPolicy 专用于 115 离线任务的安全目录策略解析：
// 1. 仅匹配 enabled != false、允许自动整理且 library_storage == "u115"、目标非中转目录的规则；
// 2. 严禁回退到本地目录或其他云存储；
// 3. 优先级：显式 storage=="u115" 且 download_path 前缀命中 > 媒体类型/二级分类匹配 > 通用 u115 目标规则。
func resolveCloud115OfflineDirectoryPolicy(
	ctx context.Context,
	database *db.DB,
	srcCloudPath string,
	mediaType domain.MediaType,
	mediaCategory string,
	stagingPrefixes []string,
) (resolvedDirectoryPolicy, bool) {
	if database == nil {
		return resolvedDirectoryPolicy{}, false
	}
	raw, ok, err := database.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return resolvedDirectoryPolicy{}, false
	}
	arr, ok := raw.([]any)
	if !ok {
		return resolvedDirectoryPolicy{}, false
	}
	cleanSrc := normalizeWiringCloudPath(srcCloudPath)
	useType, useCat := resolveDirFolderFlagsFromDB(ctx, database)
	defaultTransferType := resolveEnvDefaultTransferType(ctx, database)

	var (
		bestPrefixEntry     map[string]any
		bestPrefixLen       = -1
		bestPrefixSpec      = -1
		bestPrefixUnmatched = 0
		bestPrefixPrio      = 0

		mediaFallbackEntry     map[string]any
		mediaFallbackSpec      = -1
		mediaFallbackUnmatched = 0
		mediaFallbackPrio      = 0

		genericFallbackEntry     map[string]any
		genericFallbackSpec      = -1
		genericFallbackUnmatched = 0
		genericFallbackPrio      = 0
	)

	for _, item := range arr {
		m, isMap := item.(map[string]any)
		if !isMap {
			continue
		}
		if _, valid := isCloud115DestRuleEntry(m, stagingPrefixes); !valid {
			continue
		}
		mediaOK, spec, unmatched := directoryRuleMatchesMedia(m, mediaType, mediaCategory)
		if !mediaOK {
			continue
		}
		prio := toIntDirectoryPriority(m["priority"])

		if spec > 0 {
			if domain.IsBetterDirectoryRuleCandidate(mediaFallbackEntry != nil, spec, unmatched, prio, mediaFallbackSpec, mediaFallbackUnmatched, mediaFallbackPrio) {
				mediaFallbackEntry = m
				mediaFallbackSpec = spec
				mediaFallbackUnmatched = unmatched
				mediaFallbackPrio = prio
			}
		}

		srcStorage := normalizeCloudStorageSlug(firstMapString(m, "storage", "download_storage"))
		dlRaw := strings.TrimSpace(firstMapString(m, "download_path", "dir_src_path"))
		if dlRaw == "" {
			if domain.IsBetterDirectoryRuleCandidate(genericFallbackEntry != nil, spec, unmatched, prio, genericFallbackSpec, genericFallbackUnmatched, genericFallbackPrio) {
				genericFallbackEntry = m
				genericFallbackSpec = spec
				genericFallbackUnmatched = unmatched
				genericFallbackPrio = prio
			}
			continue
		}
		if srcStorage == offlineTransferStorageSlug && cleanSrc != "" {
			cleanDL := normalizeWiringCloudPath(dlRaw)
			if cleanDL != "" && (cleanSrc == cleanDL || (cleanDL == "/" && strings.HasPrefix(cleanSrc, "/")) || strings.HasPrefix(cleanSrc, cleanDL+"/")) {
				if len(cleanDL) > bestPrefixLen ||
					(len(cleanDL) == bestPrefixLen && domain.IsBetterDirectoryRuleCandidate(bestPrefixEntry != nil, spec, unmatched, prio, bestPrefixSpec, bestPrefixUnmatched, bestPrefixPrio)) {
					bestPrefixEntry = m
					bestPrefixLen = len(cleanDL)
					bestPrefixSpec = spec
					bestPrefixUnmatched = unmatched
					bestPrefixPrio = prio
				}
			}
		} else if domain.IsBetterDirectoryRuleCandidate(genericFallbackEntry != nil, spec, unmatched, prio, genericFallbackSpec, genericFallbackUnmatched, genericFallbackPrio) {
			// 无 storage=u115 源路径前缀匹配的 u115 媒体库规则可作为最终 u115-only 兜底
			genericFallbackEntry = m
			genericFallbackSpec = spec
			genericFallbackUnmatched = unmatched
			genericFallbackPrio = prio
		}
	}

	chosen := bestPrefixEntry
	if chosen == nil {
		chosen = mediaFallbackEntry
	}
	if chosen == nil {
		chosen = genericFallbackEntry
	}
	if chosen == nil {
		return resolvedDirectoryPolicy{}, false
	}

	pol := parseDirectoryEntryPolicyWithDefault(chosen, "", defaultTransferType)
	pol.DestStorage = offlineTransferStorageSlug
	pol.DestRoot = normalizeWiringCloudPath(pol.DestRoot)
	pol.Mode = chain.TransferModeCloud115Move
	if !pol.HasFolderFlags {
		pol.UseTypeFolder = useType
		pol.UseCatFolder = useCat
		pol.HasFolderFlags = true
	}
	if pol.DestRoot == "" || pol.DestRoot == "/" || strm.IsStagingCloudPath(pol.DestRoot, stagingPrefixes) {
		return resolvedDirectoryPolicy{}, false
	}
	return pol, true
}

type offlineVideoCandidate struct {
	FileID    string
	PickCode  string
	Path      string
	Name      string
	Size      int64
	ParentDir string
}

var (
	errOfflineTargetCIDInvalid = errors.New("offline target_cid invalid")
	errOfflineUnsafeParentDir  = errors.New("offline root resolved to unsafe shared/parent directory")
)

// defaultOfflineProtectedRootDirs 定义 115 常见的共享离线/接收根目录。
// 仅对目录路径精确相等生效，绝不影响其下的任务专属子目录（如 /云下载/Show.S01）。
var defaultOfflineProtectedRootDirs = []string{
	"/",
	"/最近接收",
	"/云下载",
	"/离线下载",
}

// collectOfflineProtectedDirRoots 汇总严禁作为单个离线任务整目录递归扫描的共享根目录集合。
// 涵盖根目录、内置共享接收目录、中转前缀以及已配置 u115 目录规则的下载/媒体库根目录本身。
func collectOfflineProtectedDirRoots(ctx context.Context, database *db.DB, stagingPrefixes []string) map[string]struct{} {
	roots := make(map[string]struct{}, len(defaultOfflineProtectedRootDirs)+len(stagingPrefixes)+8)
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		norm := normalizeWiringCloudPath(trimmed)
		if norm == "" {
			return
		}
		roots[strings.ToLower(norm)] = struct{}{}
	}
	for _, p := range defaultOfflineProtectedRootDirs {
		add(p)
	}
	for _, p := range stagingPrefixes {
		add(p)
	}
	if database != nil {
		if raw, ok, err := database.GetConfig(ctx, "Directories"); err == nil && ok && raw != nil {
			if arr, isArr := raw.([]any); isArr {
				for _, item := range arr {
					m, isMap := item.(map[string]any)
					if !isMap {
						continue
					}
					if normalizeCloudStorageSlug(firstMapString(m, "storage", "download_storage")) == offlineTransferStorageSlug {
						add(firstMapString(m, "download_path", "dir_src_path"))
					}
					if normalizeCloudStorageSlug(firstMapString(m, "library_storage", "dir_dest_storage")) == offlineTransferStorageSlug {
						add(firstMapString(m, "library_path", "dir_dest_path"))
					}
				}
			}
		}
	}
	return roots
}

// isProtectedOfflineDirRoot 仅按精确路径（大小写不敏感）判断是否命中受保护的共享根目录本身。
func isProtectedOfflineDirRoot(cloudPath string, protectedRoots map[string]struct{}) bool {
	norm := normalizeWiringCloudPath(cloudPath)
	if norm == "" || norm == "/" {
		return true
	}
	_, ok := protectedRoots[strings.ToLower(norm)]
	return ok
}

// isSingleVideoOfflineTaskName 判断离线任务名是否显式携带受支持的单视频文件扩展名。
func isSingleVideoOfflineTaskName(taskName string) bool {
	name := strings.TrimSpace(taskName)
	if name == "" || strings.ContainsAny(name, `/\`) {
		return false
	}
	return chain.IsSupportedLocalVideoExt(path.Ext(name))
}

// dirNameMatchesSingleVideoTask 判断 115 目录名是否与单文件任务名匹配（允许同名目录或去后缀包裹目录）。
func dirNameMatchesSingleVideoTask(dirName, taskName string) bool {
	dn := strings.TrimSpace(dirName)
	tn := strings.TrimSpace(taskName)
	if dn == "" || tn == "" {
		return false
	}
	if strings.EqualFold(dn, tn) {
		return true
	}
	stem := strings.TrimSuffix(tn, path.Ext(tn))
	return stem != "" && strings.EqualFold(dn, stem)
}

// checkUnsafeOfflineDirWalk 在进入递归扫描目录前的终极 Fail-Closed 护栏，
// 防止因 115 返回共享保存目录 CID（如 file_id == wp_path_id）导致将目录内其他无关影片整目录误整理。
func checkUnsafeOfflineDirWalk(rootItem *cloud115.FileItem, rec cloud115.OfflineTaskRecord, protectedRoots map[string]struct{}) string {
	if rootItem == nil || !rootItem.IsDir {
		return ""
	}
	fid := strings.TrimSpace(rootItem.FileID)
	wp := strings.TrimSpace(rec.WPPathID)
	normPath := normalizeWiringCloudPath(rootItem.Path)
	if fid == "" || fid == "0" || normPath == "" || normPath == "/" {
		return fmt.Sprintf("115 离线目录安全护栏拦截：目录(%s, file_id=%s)指向根路径或无效 CID，已禁止整目录遍历", normPath, fid)
	}
	if wp != "" && wp != "0" && fid == wp {
		return fmt.Sprintf("115 离线目录安全护栏拦截：file_id(%s) 与保存目录 wp_path_id 相同(%s)，已禁止整目录遍历", fid, normPath)
	}
	if isProtectedOfflineDirRoot(normPath, protectedRoots) {
		return fmt.Sprintf("115 离线目录安全护栏拦截：目录 %s 为共享下载/中转/媒体库根目录，已禁止整目录遍历", normPath)
	}
	if isSingleVideoOfflineTaskName(rec.Name) && !dirNameMatchesSingleVideoTask(rootItem.Name, rec.Name) {
		return fmt.Sprintf("115 离线目录安全护栏拦截：单文件任务(%s)解析为无关目录 %s，已禁止整目录遍历", strings.TrimSpace(rec.Name), normPath)
	}
	return ""
}

// parsePositiveCloud115CID 校验非根正整数 115 目录 CID（拒绝空值、"0"、负数及非数字）。
func parsePositiveCloud115CID(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return "", false
		}
	}
	norm := strings.TrimLeft(trimmed, "0")
	if norm == "" {
		return "", false
	}
	return norm, true
}

// resolveOfflineTargetCIDRoot 将离线任务记录中显式指定的 target_cid 安全解析为云盘目标整理目录根路径。
// 严格遵循 Fail-Closed 护栏：必须为非根正整数目录 CID、对应已存在的 115 目录、且绝不能落回根目录 "/" 或中转目录。
func resolveOfflineTargetCIDRoot(
	ctx context.Context,
	deps offlineSyncJobDeps,
	rec cloud115.OfflineTaskRecord,
	stagingPrefixes []string,
) (destRoot string, hasExplicitTarget bool, err error) {
	rawCID := strings.TrimSpace(rec.TargetCID)
	if rawCID == "" {
		return "", false, nil
	}
	normCID, valid := parsePositiveCloud115CID(rawCID)
	if !valid {
		return "", true, fmt.Errorf("%w: 离线任务目标整理目录 CID(%q) 无效，必须为非根正整数目录 CID", errOfflineTargetCIDInvalid, rawCID)
	}

	var resolvedPath string
	if deps.Transfer.DB != nil {
		if cached, cerr := deps.Transfer.DB.GetCloudFileCacheByID(ctx, offlineTransferStorageSlug, normCID); cerr == nil && cached != nil && cached.IsDir && strings.TrimSpace(cached.CloudPath) != "" {
			resolvedPath = normalizeWiringCloudPath(cached.CloudPath)
		}
	}
	if resolvedPath == "" && deps.Cloud115 != nil {
		info, gerr := deps.Cloud115.GetInfoByID(ctx, domain.QoSP1Transfer, normCID)
		if gerr != nil {
			return "", true, gerr
		}
		if info == nil {
			return "", true, fmt.Errorf("%w: 目标整理目录 CID(%s) 在 115 网盘中不存在", errOfflineTargetCIDInvalid, normCID)
		}
		if fc := strings.TrimSpace(info.FileCategory.String()); fc != "" && fc != "0" {
			return "", true, fmt.Errorf("%w: 目标整理目录 CID(%s) 不是有效目录", errOfflineTargetCIDInvalid, normCID)
		}
		if full := strings.TrimSpace(info.FullCloudPath()); full != "" {
			resolvedPath = normalizeWiringCloudPath(full)
		} else if fn := strings.TrimSpace(info.FileName); fn != "" {
			resolvedPath = normalizeWiringCloudPath("/" + fn)
		}
	}

	if resolvedPath == "" || resolvedPath == "/" {
		return "", true, fmt.Errorf("%w: 目标整理目录 CID(%s) 无法解析为有效非根云盘路径", errOfflineTargetCIDInvalid, normCID)
	}
	if strm.IsStagingCloudPath(resolvedPath, stagingPrefixes) {
		return "", true, fmt.Errorf("%w: 目标整理目录 %s 命中中转目录护栏，禁止作为整理目标", errOfflineTargetCIDInvalid, resolvedPath)
	}
	return resolvedPath, true, nil
}

func processCompletedOfflineTask(ctx context.Context, deps offlineSyncJobDeps, rec cloud115.OfflineTaskRecord) string {
	lockKey := rec.StorageSlug + ":" + strings.ToLower(strings.TrimSpace(rec.InfoHash))
	if !acquireOfflineTransferInFlight(lockKey) {
		return "deferred"
	}
	defer releaseOfflineTransferInFlight(lockKey)

	stagingPrefixes := deps.stagingPrefixes()
	explicitTargetRoot, hasExplicitTarget, targetErr := resolveOfflineTargetCIDRoot(ctx, deps, rec, stagingPrefixes)
	if targetErr != nil {
		if isCloud115GuardError(targetErr) {
			return "deferred"
		}
		if errors.Is(targetErr, errOfflineTargetCIDInvalid) {
			_, _ = deps.Cloud115.UpdateOfflineTaskState(ctx, rec.InfoHash, "skipped", targetErr.Error(), false)
			return "skipped"
		}
		return recordOfflineTransferFailure(ctx, deps, rec, "解析目标整理目录 target_cid 失败: "+targetErr.Error())
	}
	if !hasExplicitTarget && !hasAnyCloud115AutoTransferRule(ctx, deps.Transfer.DB, stagingPrefixes) {
		_, _ = deps.Cloud115.UpdateOfflineTaskState(ctx, rec.InfoHash, "skipped", "未配置 115 云盘整理目标目录规则，已跳过自动整理", false)
		return "skipped"
	}
	if deps.Transfer.TransferChain == nil {
		return recordOfflineTransferFailure(ctx, deps, rec, "整理引擎未就绪")
	}

	protectedRoots := collectOfflineProtectedDirRoots(ctx, deps.Transfer.DB, stagingPrefixes)
	preloadedDirEntries := make(map[string][]cloud115.FileItem)
	rootItem, parentCID, lookupErr := resolveOfflineRootItem(ctx, deps.Cloud115, rec, protectedRoots, preloadedDirEntries)
	if lookupErr != nil {
		if isCloud115GuardError(lookupErr) {
			return "deferred"
		}
		if errors.Is(lookupErr, errOfflineUnsafeParentDir) {
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "115 离线落地定位触发共享父目录安全护栏，已安全跳过",
					"mode", "offline_transfer", "hash", rec.InfoHash, "task_name", rec.Name,
					"file_id", rec.FileID, "wp_path_id", rec.WPPathID, "error", lookupErr.Error())
			}
			_, _ = deps.Cloud115.UpdateOfflineTaskState(ctx, rec.InfoHash, "skipped", lookupErr.Error(), false)
			return "skipped"
		}
		return recordOfflineTransferFailure(ctx, deps, rec, "定位离线落地路径失败: "+lookupErr.Error())
	}
	if rootItem == nil {
		_, _ = deps.Cloud115.UpdateOfflineTaskState(ctx, rec.InfoHash, "skipped", "115 离线落地文件已不存在或已被移动", false)
		return "skipped"
	}

	var candidates []offlineVideoCandidate
	var skippedBlurays int
	var excludedByWords int
	excludeRootPath := rootItem.Path
	if !rootItem.IsDir {
		excludeRootPath = path.Dir(rootItem.Path)
	}
	loadExcludeMatcher := func() *chain.TransferExcludeMatcher {
		return chain.LoadTransferExcludeMatcher(ctx, deps.Transfer.DB, asSlogLogger(deps.Logger))
	}

	if rootItem.IsDir {
		if guardReason := checkUnsafeOfflineDirWalk(rootItem, rec, protectedRoots); guardReason != "" {
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "115 离线整理触发遍历前共享目录安全护栏，已拒绝整目录扫描",
					"mode", "offline_transfer", "hash", rec.InfoHash, "task_name", rec.Name,
					"file_id", rootItem.FileID, "wp_path_id", rec.WPPathID, "path", rootItem.Path, "reason", guardReason)
			}
			_, _ = deps.Cloud115.UpdateOfflineTaskState(ctx, rec.InfoHash, "skipped", guardReason, false)
			return "skipped"
		}
		rawList, bdSkipped, walkErr := walkCloud115OfflineVideoFiles(ctx, deps.Cloud115, rootItem.FileID, rootItem.Path, preloadedDirEntries)
		if walkErr != nil {
			if isCloud115GuardError(walkErr) {
				return "deferred"
			}
			return recordOfflineTransferFailure(ctx, deps, rec, "遍历离线目录失败: "+walkErr.Error())
		}
		skippedBlurays = bdSkipped
		// 大目录遍历受 QPS 限制可能耗时较长，遍历结束后进入候选过滤前再加载最新整理屏蔽词快照
		matcher := loadExcludeMatcher()
		for _, cand := range rawList {
			if shouldSkipOfflineVideoCandidate(cand.Path, excludeRootPath, matcher) {
				excludedByWords++
				continue
			}
			candidates = append(candidates, cand)
		}
	} else {
		baseName := strings.TrimSpace(rootItem.Name)
		if baseName == "" {
			baseName = path.Base(rootItem.Path)
		}
		if strings.HasPrefix(baseName, ".") || !chain.IsSupportedLocalVideoExt(path.Ext(baseName)) {
			_, _ = deps.Cloud115.UpdateOfflineTaskState(ctx, rec.InfoHash, "skipped", "离线落地文件非支持视频格式，已跳过整理", false)
			return "skipped"
		}
		matcher := loadExcludeMatcher()
		if shouldSkipOfflineVideoCandidate(rootItem.Path, excludeRootPath, matcher) {
			_, _ = deps.Cloud115.UpdateOfflineTaskState(ctx, rec.InfoHash, "skipped", "离线视频命中整理屏蔽词或样本噪音规则，已跳过", false)
			return "skipped"
		}
		parentDir := normalizeWiringCloudPath(path.Dir(rootItem.Path))
		if parentCID != "" && parentCID != "0" {
			if _, alreadyLoaded := preloadedDirEntries[parentDir]; !alreadyLoaded {
				if entries, lerr := deps.Cloud115.ListDirLimited(ctx, domain.QoSP1Transfer, parentCID, parentDir, maxOfflineDirExpandFiles); lerr == nil {
					preloadedDirEntries[parentDir] = entries
				}
			}
		}
		candidates = append(candidates, offlineVideoCandidate{
			FileID:    rootItem.FileID,
			PickCode:  rootItem.PickCode,
			Path:      rootItem.Path,
			Name:      baseName,
			Size:      rootItem.Size,
			ParentDir: parentDir,
		})
	}

	if len(candidates) == 0 {
		reason := "离线目录内未发现可整理视频文件，已跳过"
		if skippedBlurays > 0 {
			reason = "离线目录为蓝光 BDMV 原盘结构，已保护跳过拆流"
		} else if excludedByWords > 0 {
			reason = "离线目录内视频全部命中屏蔽词/样片过滤，已跳过"
		}
		_, _ = deps.Cloud115.UpdateOfflineTaskState(ctx, rec.InfoHash, "skipped", reason, false)
		return "skipped"
	}

	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Path < candidates[j].Path })

	usedRelPaths := make(map[string]int, len(candidates))
	var (
		succeededCount int
		skippedCount   int
		errMsgs        []string
	)
	for _, cand := range candidates {
		if ctx.Err() != nil {
			return "deferred"
		}
		if cooling, _, _ := checkTransferCloudGuard(deps.Transfer); cooling {
			return "deferred"
		}
		// 逐文件整理前轻量刷新整理屏蔽词（DB 配置快照与编译规则均命中进程内缓存），
		// 消除大任务逐文件移动窗口期内用户新增/更新 TransferExcludeWords 后的规则滞后。
		if latestMatcher := loadExcludeMatcher(); latestMatcher != nil && !latestMatcher.IsEmpty() {
			if matched, rule := latestMatcher.Match(cand.Path, excludeRootPath); matched {
				excludedByWords++
				if deps.Logger != nil {
					deps.Logger.InfoContext(ctx, "115 离线整理命中最新整理屏蔽词，已跳过文件",
						"mode", "offline_transfer", "hash", rec.InfoHash, "file", cand.Name, "path", cand.Path, "rule", rule)
				}
				continue
			}
		}

		parsed, media, recErr := recognizeOfflineCandidate(ctx, deps.Transfer, cand, rootItem.Path, rec.Name)
		if recErr != nil || media == nil {
			msg := "无法识别媒体信息"
			if recErr != nil {
				msg = recErr.Error()
			}
			errMsgs = append(errMsgs, cand.Name+": "+msg)
			continue
		}

		pol, matchedRule := resolveCloud115OfflineDirectoryPolicy(ctx, deps.Transfer.DB, cand.Path, media.Type, media.Category, stagingPrefixes)
		if hasExplicitTarget {
			if !matchedRule {
				useType, useCat := resolveDirFolderFlagsFromDB(ctx, deps.Transfer.DB)
				pol = resolvedDirectoryPolicy{
					DestStorage:    offlineTransferStorageSlug,
					DestRoot:       explicitTargetRoot,
					Mode:           chain.TransferModeCloud115Move,
					HasFolderFlags: true,
					UseTypeFolder:  useType,
					UseCatFolder:   useCat,
				}
			} else {
				pol.DestStorage = offlineTransferStorageSlug
				pol.DestRoot = explicitTargetRoot
				pol.Mode = chain.TransferModeCloud115Move
			}
			matchedRule = true
		}
		if !matchedRule {
			skippedCount++
			continue
		}

		rel, relErr := buildStandardMediaRelPathForRootWithMeta(ctx, deps.Transfer.DB, deps.Transfer.CategoryMatcher, deps.Transfer.MediaChain, parsed, media, cand.Path, pol.DestRoot, pol.HasFolderFlags, pol.UseTypeFolder, pol.UseCatFolder, deps.Transfer.RenameHooks)
		if relErr != nil {
			errMsgs = append(errMsgs, cand.Name+": 生成目标路径失败: "+relErr.Error())
			continue
		}
		rel = ensureUniqueBatchRelPath(rel, usedRelPaths, cand.Path, rootItem.Path)

		season := 0
		hasSeason := false
		if parsed != nil && parsed.BeginSeason != nil {
			season = *parsed.BeginSeason
			hasSeason = true
		}

		companions := matchOfflineCloudCompanions(cand, rel.Base(), preloadedDirEntries[cand.ParentDir])
		_, execErr := deps.Transfer.TransferChain.Execute(ctx, chain.TransferTask{
			SrcStorage:      offlineTransferStorageSlug,
			SrcPath:         cand.Path,
			SrcRemoteFileID: cand.FileID,
			SrcPickCode:     cand.PickCode,
			DestStorage:     offlineTransferStorageSlug,
			DestRoot:        pol.DestRoot,
			StorageSlug:     offlineTransferStorageSlug,
			MediaRelPath:    rel,
			Mode:            chain.TransferModeCloud115Move,
			SourceRoot:      pol.SourceRoot,
			OverwriteMode:   pol.OverwriteMode,
			Scraping:        pol.Scraping,
			SkipStrm:        pol.SkipStrm,
			Media:           media,
			Parsed:          parsed,
			DownloadHash:    strings.ToLower(strings.TrimSpace(rec.InfoHash)),
			Season:          season,
			HasSeason:       hasSeason,
			Episodes:        extractEpisodesFromParsed(parsed),
			FileSize:        cand.Size,
			CompanionFiles:  companions,
			StagingPrefixes: stagingPrefixes,
			TransferSource:  "offline",
		})
		if execErr != nil {
			if isCloud115GuardError(execErr) {
				return "deferred"
			}
			errMsgs = append(errMsgs, cand.Name+": "+execErr.Error())
			continue
		}
		succeededCount++
	}

	if len(errMsgs) > 0 {
		errSummary := strings.Join(errMsgs, "; ")
		if len(errSummary) > 360 {
			errSummary = errSummary[:360] + "..."
		}
		return recordOfflineTransferFailure(ctx, deps, rec, errSummary)
	}
	if succeededCount == 0 {
		reason := "无匹配的 115 媒体库目录规则，已跳过自动整理"
		if skippedCount > 0 {
			reason = fmt.Sprintf("共 %d 个视频未匹配到 115 目标目录规则，已跳过", skippedCount)
		} else if excludedByWords > 0 {
			reason = "离线目录内视频全部命中屏蔽词/样片过滤，已跳过"
		}
		_, _ = deps.Cloud115.UpdateOfflineTaskState(ctx, rec.InfoHash, "skipped", reason, false)
		return "skipped"
	}

	if err := deps.Cloud115.MarkOfflineTransferred(ctx, rec.InfoHash); err != nil {
		return recordOfflineTransferFailure(ctx, deps, rec, "标记已整理状态失败: "+err.Error())
	}
	if deps.Logger != nil {
		deps.Logger.InfoContext(ctx, fmt.Sprintf("115 离线任务整理入库完成：%s（%d 个视频）", rec.Name, succeededCount),
			"mode", "offline_transfer", "hash", rec.InfoHash, "count", succeededCount, "skipped", skippedCount)
	}
	return "transferred"
}

func recordOfflineTransferFailure(ctx context.Context, deps offlineSyncJobDeps, rec cloud115.OfflineTaskRecord, errMsg string) string {
	nextRetries := rec.Retries + 1
	nextState := "pending"
	if nextRetries >= offlineTransferMaxRetries {
		nextState = "failed"
	}
	_, _ = deps.Cloud115.UpdateOfflineTaskState(ctx, rec.InfoHash, nextState, errMsg, true)
	if deps.Logger != nil {
		deps.Logger.WarnContext(ctx, fmt.Sprintf("115 离线任务整理失败（第 %d/%d 次）：%s", nextRetries, offlineTransferMaxRetries, rec.Name),
			"mode", "offline_transfer", "hash", rec.InfoHash, "state", nextState, "error", errMsg)
	}
	if nextState == "failed" {
		return "failed"
	}
	return "deferred"
}

// locateOfflineEntryInParentDir 在已识别为父保存目录（如 /最近接收、/云下载）的目录内，
// 严格按离线任务名精准定位单任务产物（单文件或专属子目录），绝不将整个父目录作为任务产物返回。
func locateOfflineEntryInParentDir(
	ctx context.Context,
	cli *cloud115.Client,
	parentCID string,
	parentPath string,
	taskName string,
	protectedRoots map[string]struct{},
	preloadedDirEntries map[string][]cloud115.FileItem,
	fromUnsafeParent bool,
) (*cloud115.FileItem, string, error) {
	normParent := normalizeWiringCloudPath(parentPath)
	parentCID = strings.TrimSpace(parentCID)
	if parentCID == "" || parentCID == "0" || normParent == "" || normParent == "/" {
		return nil, "", fmt.Errorf("%w: 父目录路径(%s)或 CID(%s)无效，拒绝回退扫描", errOfflineUnsafeParentDir, normParent, parentCID)
	}

	wantName := strings.TrimSpace(taskName)
	if wantName == "" || wantName == "." || wantName == ".." || strings.ContainsAny(wantName, `/\`) {
		return nil, "", fmt.Errorf("%w: 115 返回共享父目录 %s，且离线任务名(%q)无法精确定位子项，为防误整理目录内其他文件已安全跳过", errOfflineUnsafeParentDir, normParent, wantName)
	}

	entries, err := cli.ListDirLimited(ctx, domain.QoSP1Transfer, parentCID, normParent, maxOfflineDirExpandFiles)
	if err != nil {
		return nil, "", err
	}
	if preloadedDirEntries != nil {
		preloadedDirEntries[normParent] = entries
	}

	pickMatched := func(items []cloud115.FileItem) (*cloud115.FileItem, bool, error) {
		var exact, fold []cloud115.FileItem
		seenExact := make(map[string]struct{})
		seenFold := make(map[string]struct{})
		for _, ent := range items {
			entName := strings.TrimSpace(ent.Name)
			if entName == "" {
				entName = path.Base(normalizeWiringCloudPath(ent.Path))
			}
			entID := strings.TrimSpace(ent.FileID)
			if entName == "" || entID == "" || entID == "0" || entID == parentCID {
				continue
			}
			if entName == wantName {
				if _, dup := seenExact[entID]; !dup {
					seenExact[entID] = struct{}{}
					exact = append(exact, ent)
				}
			} else if strings.EqualFold(entName, wantName) {
				if _, dup := seenFold[entID]; !dup {
					seenFold[entID] = struct{}{}
					fold = append(fold, ent)
				}
			}
		}
		candidates := exact
		if len(candidates) == 0 {
			candidates = fold
		}
		if len(candidates) == 0 {
			return nil, false, nil
		}
		if len(candidates) > 1 && isSingleVideoOfflineTaskName(wantName) {
			var filesOnly []cloud115.FileItem
			for _, c := range candidates {
				if !c.IsDir {
					filesOnly = append(filesOnly, c)
				}
			}
			if len(filesOnly) == 1 {
				candidates = filesOnly
			}
		}
		if len(candidates) > 1 {
			return nil, true, fmt.Errorf("%w: 父目录 %s 下存在 %d 个同名子项(%q)，存在歧义已安全跳过", errOfflineUnsafeParentDir, normParent, len(candidates), wantName)
		}
		picked := candidates[0]
		pickedName := strings.TrimSpace(picked.Name)
		if pickedName == "" {
			pickedName = wantName
		}
		pickedPath := normalizeWiringCloudPath(path.Join(normParent, pickedName))
		if pickedPath == "" || pickedPath == "/" || strings.EqualFold(pickedPath, normParent) {
			return nil, true, fmt.Errorf("%w: 定位到的子项路径异常(%s)", errOfflineUnsafeParentDir, pickedPath)
		}
		picked.Storage = offlineTransferStorageSlug
		picked.Name = pickedName
		picked.Path = pickedPath
		if picked.IsDir && isProtectedOfflineDirRoot(picked.Path, protectedRoots) {
			return nil, true, fmt.Errorf("%w: 定位到的子目录 %s 命中受保护共享根目录，已安全跳过", errOfflineUnsafeParentDir, picked.Path)
		}
		return &picked, true, nil
	}

	if picked, found, matchErr := pickMatched(entries); matchErr != nil {
		return nil, "", matchErr
	} else if found && picked != nil {
		return picked, parentCID, nil
	}

	// 父目录未返回项或命中列举上限截断时，补充一次按精确路径查询兜底（仅接受明确子项）
	if len(entries) == 0 || len(entries) >= maxOfflineDirExpandFiles {
		candidatePath := normalizeWiringCloudPath(path.Join(normParent, wantName))
		item, serr := cli.GetItemStrict(ctx, candidatePath)
		if serr != nil {
			return nil, "", serr
		}
		if item != nil {
			itemID := strings.TrimSpace(item.FileID)
			itemPath := normalizeWiringCloudPath(item.Path)
			if itemID == "" || itemID == "0" || itemID == parentCID || itemPath == "" || itemPath == "/" || strings.EqualFold(itemPath, normParent) {
				return nil, "", fmt.Errorf("%w: 精确路径查询(%s)返回了父目录本身或无效节点，已安全跳过", errOfflineUnsafeParentDir, candidatePath)
			}
			if item.IsDir && isProtectedOfflineDirRoot(itemPath, protectedRoots) {
				return nil, "", fmt.Errorf("%w: 精确路径查询(%s)命中受保护共享根目录，已安全跳过", errOfflineUnsafeParentDir, itemPath)
			}
			item.Path = itemPath
			if strings.TrimSpace(item.Name) == "" {
				item.Name = path.Base(itemPath)
			}
			return item, parentCID, nil
		}
	}

	if fromUnsafeParent {
		return nil, "", fmt.Errorf("%w: 115 返回的 file_id 指向共享父目录 %s，且目录内未找到名为 %q 的目标子项，为防误整理目录内其他文件已安全跳过", errOfflineUnsafeParentDir, normParent, wantName)
	}
	return nil, "", nil
}

func resolveOfflineRootItem(
	ctx context.Context,
	cli *cloud115.Client,
	rec cloud115.OfflineTaskRecord,
	protectedRoots map[string]struct{},
	preloadedDirEntries map[string][]cloud115.FileItem,
) (*cloud115.FileItem, string, error) {
	fid := strings.TrimSpace(rec.FileID)
	wp := strings.TrimSpace(rec.WPPathID)
	taskName := strings.TrimSpace(rec.Name)

	if fid != "" && fid != "0" {
		info, err := cli.GetInfoByID(ctx, domain.QoSP1Transfer, fid)
		if err != nil {
			return nil, "", err
		}
		if info == nil {
			return nil, "", nil
		}
		isDir := strings.TrimSpace(info.FileCategory.String()) == "0"
		var segs []string
		var parentCID string
		for _, p := range info.Paths {
			pid := strings.TrimSpace(p.FileID.String())
			if pid != "" && pid != "0" {
				parentCID = pid
			}
			if strings.TrimSpace(p.Name) != "" && pid != "0" {
				segs = append(segs, strings.TrimSpace(p.Name))
			}
		}
		// 目录节点严禁用 rec.Name 冒充目录名，避免掩盖共享父目录或绕过单文件目录名校验
		name := strings.TrimSpace(info.FileName)
		if name == "" && !isDir {
			name = taskName
		}
		if name != "" {
			segs = append(segs, name)
		}
		fullPath := normalizeWiringCloudPath("/" + strings.Join(segs, "/"))
		resolvedID := firstNonEmptyWiring(strings.TrimSpace(info.FileID.String()), fid)

		if isDir {
			sameAsWP := wp != "" && wp != "0" && (fid == wp || resolvedID == wp)
			hitProtectedRoot := isProtectedOfflineDirRoot(fullPath, protectedRoots)
			singleFileDirMismatch := isSingleVideoOfflineTaskName(taskName) && !dirNameMatchesSingleVideoTask(info.FileName, taskName)
			if sameAsWP || hitProtectedRoot || singleFileDirMismatch {
				return locateOfflineEntryInParentDir(ctx, cli, resolvedID, fullPath, taskName, protectedRoots, preloadedDirEntries, true)
			}
		}

		if fullPath == "" || fullPath == "/" {
			return nil, "", fmt.Errorf("无法从 115 元数据还原有效路径(file_id=%s)", fid)
		}
		if !isDir && (parentCID == "" || parentCID == "0") && wp != "" && wp != "0" && wp != resolvedID {
			parentCID = wp
		}
		sz := parseOfflineAnyInt64(info.SizeByte)
		if sz <= 0 {
			sz = parseOfflineAnyInt64(info.Size)
		}
		return &cloud115.FileItem{
			Storage:  offlineTransferStorageSlug,
			FileID:   resolvedID,
			PickCode: strings.TrimSpace(info.PickCode),
			Name:     name,
			Path:     fullPath,
			Size:     sz,
			SHA1:     strings.TrimSpace(info.SHA1),
			IsDir:    isDir,
		}, parentCID, nil
	}

	// 兜底：无 file_id 时基于 wp_path_id + name 在父目录内精确查找目标子项
	if wp != "" && wp != "0" {
		if taskName == "" {
			return nil, "", fmt.Errorf("%w: 离线任务缺少 file_id 且任务名为空，拒绝按父目录 wp_path_id(%s) 扫描", errOfflineUnsafeParentDir, wp)
		}
		parentInfo, err := cli.GetInfoByID(ctx, domain.QoSP1Transfer, wp)
		if err != nil {
			return nil, "", err
		}
		if parentInfo == nil {
			return nil, "", nil
		}
		var segs []string
		for _, p := range parentInfo.Paths {
			pid := strings.TrimSpace(p.FileID.String())
			if strings.TrimSpace(p.Name) != "" && pid != "0" {
				segs = append(segs, strings.TrimSpace(p.Name))
			}
		}
		if pn := strings.TrimSpace(parentInfo.FileName); pn != "" {
			segs = append(segs, pn)
		}
		parentPath := normalizeWiringCloudPath("/" + strings.Join(segs, "/"))
		return locateOfflineEntryInParentDir(ctx, cli, wp, parentPath, taskName, protectedRoots, preloadedDirEntries, false)
	}
	return nil, "", nil
}

func walkCloud115OfflineVideoFiles(
	ctx context.Context,
	cli *cloud115.Client,
	rootID, rootPath string,
	cache map[string][]cloud115.FileItem,
) ([]offlineVideoCandidate, int, error) {
	var out []offlineVideoCandidate
	skippedBlurays := 0
	visitedDirs := make(map[string]bool)

	var walk func(dirID, dirPath string, depth int) error
	walk = func(dirID, dirPath string, depth int) error {
		if depth > maxOfflineDirExpandDepth || len(out) >= maxOfflineDirExpandFiles || ctx.Err() != nil {
			return ctx.Err()
		}
		normDir := normalizeWiringCloudPath(dirPath)
		visitKey := dirID + "|" + normDir
		if visitedDirs[visitKey] {
			return nil
		}
		visitedDirs[visitKey] = true

		entries, err := cli.ListDirLimited(ctx, domain.QoSP1Transfer, dirID, normDir, maxOfflineDirExpandFiles)
		if err != nil {
			return err
		}
		if cache != nil {
			cache[normDir] = entries
		}

		// 若当前目录构成蓝光原盘（含 BDMV 子目录），严禁拆碎内部 m2ts 流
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
				name = path.Base(normalizeWiringCloudPath(ent.Path))
			}
			if name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			entPath := normalizeWiringCloudPath(ent.Path)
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
			out = append(out, offlineVideoCandidate{
				FileID:    strings.TrimSpace(ent.FileID),
				PickCode:  strings.TrimSpace(ent.PickCode),
				Path:      entPath,
				Name:      name,
				Size:      ent.Size,
				ParentDir: normDir,
			})
			if len(out) >= maxOfflineDirExpandFiles {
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

func shouldSkipOfflineVideoCandidate(filePath, rootPath string, matcher *chain.TransferExcludeMatcher) bool {
	base := strings.TrimSpace(path.Base(filePath))
	if base == "" || base == "/" || strings.HasPrefix(base, ".") {
		return true
	}
	if matcher != nil {
		if matched, _ := matcher.Match(filePath, rootPath); matched {
			return true
		}
	}
	cleanFile := path.Clean(strings.ReplaceAll(strings.TrimSpace(filePath), "\\", "/"))
	cleanRoot := ""
	if trimmedRoot := strings.TrimSpace(rootPath); trimmedRoot != "" {
		cleanRoot = path.Clean(strings.ReplaceAll(trimmedRoot, "\\", "/"))
	}
	rel := strings.TrimPrefix(cleanFile, "/")
	if cleanRoot != "" && cleanRoot != "." {
		if cleanRoot == "/" {
			rel = strings.TrimPrefix(cleanFile, "/")
		} else if cleanFile == cleanRoot {
			rel = ""
		} else if strings.HasPrefix(cleanFile, cleanRoot+"/") {
			rel = strings.TrimPrefix(cleanFile, cleanRoot+"/")
		}
	}
	lowRel := strings.ToLower(rel)
	for _, seg := range strings.Split(lowRel, "/") {
		switch strings.TrimSpace(seg) {
		case "sample", "samples", "extras", "extra", "bonus", "featurettes", "specials", "menu", "menus", "scans", "cd", "cds", "ost", "sp", "sps", "ncop", "nced", "pv", "cm":
			return true
		}
	}
	lowBase := strings.ToLower(base)
	for _, kw := range []string{"sample", "trailer", "ncop", "nced"} {
		if strings.Contains(lowBase, "."+kw+".") || strings.Contains(lowBase, "-"+kw+".") || strings.Contains(lowBase, "_"+kw+".") || strings.HasPrefix(lowBase, kw+".") {
			return true
		}
	}
	return false
}

func recognizeOfflineCandidate(
	ctx context.Context,
	deps transferJobDeps,
	cand offlineVideoCandidate,
	rootPath string,
	taskName string,
) (*domain.ParsedMedia, *domain.MediaInfo, error) {
	dirChain := buildDirChainForFile(cand.Path, rootPath)
	if len(dirChain) == 0 && strings.TrimSpace(taskName) != "" && strings.TrimSpace(taskName) != cand.Name {
		dirChain = []string{strings.TrimSpace(taskName)}
	}
	var (
		parsed *domain.ParsedMedia
		media  *domain.MediaInfo
	)
	if deps.MediaChain != nil {
		parsed, media, _ = deps.MediaChain.Recognize(ctx, cand.Name, "", dirChain, true)
	} else if deps.Recognizer != nil {
		parsed, _ = deps.Recognizer.Parse(ctx, cand.Name, "", dirChain, true)
	}
	if parsed == nil {
		baseTitle := strings.TrimSuffix(cand.Name, filepath.Ext(cand.Name))
		parsed = &domain.ParsedMedia{
			IsFile:    true,
			OrgString: cand.Name,
			Title:     baseTitle,
			CNName:    baseTitle,
			Type:      domain.MediaTypeMovie,
		}
	}
	if media == nil {
		media = buildFallbackMediaInfo(parsed, nil, nil, 0, "")
	}
	if media != nil && media.Category == "" && deps.CategoryMatcher != nil {
		media.Category = strings.TrimSpace(deps.CategoryMatcher.MatchMediaInfo(media))
	}
	return parsed, media, nil
}

func matchOfflineCloudCompanions(cand offlineVideoCandidate, targetMainBase string, siblings []cloud115.FileItem) []chain.CompanionFile {
	if len(siblings) == 0 {
		return nil
	}
	videoStem := strings.TrimSuffix(cand.Name, path.Ext(cand.Name))
	targetStem := strings.TrimSuffix(targetMainBase, path.Ext(targetMainBase))
	if videoStem == "" || targetStem == "" {
		return nil
	}
	lowVideoStem := strings.ToLower(videoStem)
	// 先收集同目录其他更长主视频主干，防止短主干视频抢走长主干视频（如 Director.Cut）的伴生字幕
	var longerLowVideoStems []string
	for _, ent := range siblings {
		if ent.IsDir || ent.FileID == "" || ent.FileID == cand.FileID {
			continue
		}
		name := strings.TrimSpace(ent.Name)
		ext := path.Ext(name)
		if name == "" || !chain.IsSupportedLocalOrganizeMediaExt(ext) {
			continue
		}
		otherStem := strings.TrimSuffix(name, ext)
		lowOther := strings.ToLower(otherStem)
		if len(lowOther) > len(lowVideoStem) && strings.HasPrefix(lowOther, lowVideoStem) {
			longerLowVideoStems = append(longerLowVideoStems, lowOther)
		}
	}
	var comps []chain.CompanionFile
	for _, ent := range siblings {
		if ent.IsDir || ent.FileID == "" || ent.FileID == cand.FileID {
			continue
		}
		name := strings.TrimSpace(ent.Name)
		if name == "" || !isCompanionSubtitleFile(name) {
			continue
		}
		lowName := strings.ToLower(name)
		if !strings.HasPrefix(lowName, lowVideoStem) {
			continue
		}
		suffix := name[len(videoStem):]
		if suffix == "" || (suffix[0] != '.' && suffix[0] != '_' && suffix[0] != '-') {
			continue
		}
		ownedByLonger := false
		for _, longer := range longerLowVideoStems {
			if len(lowName) > len(longer) && strings.HasPrefix(lowName, longer) {
				ch := lowName[len(longer)]
				if ch == '.' || ch == '_' || ch == '-' {
					ownedByLonger = true
					break
				}
			}
		}
		if ownedByLonger {
			continue
		}
		comps = append(comps, chain.CompanionFile{
			SrcPath:      ent.Path,
			RemoteFileID: ent.FileID,
			TargetName:   targetStem + suffix,
		})
	}
	return comps
}
