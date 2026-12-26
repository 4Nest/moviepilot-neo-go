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
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

const (
	directoryMonitorStateConfigKey             = "DirectoryMonitorProcessedState"
	directoryMonitorDefaultStableWindow        = 30 * time.Second
	directoryMonitorBackfillSkewTolerance      = 2 * time.Second
	directoryMonitorContradictionSkewTolerance = 5 * time.Second
	maxDirectoryMonitorStateEntries            = 20000
	directoryMonitorMaxLastErrorRunes          = 200
)

var directoryMonitorFailureBackoffSteps = [...]time.Duration{
	2 * time.Minute,
	8 * time.Minute,
	30 * time.Minute,
	2 * time.Hour,
	12 * time.Hour,
}

type directoryMonitorFileFingerprint struct {
	Path          string `json:"path,omitempty"`
	Size          int64  `json:"size"`
	MtimeUnixNano int64  `json:"mtime_unix_nano"`
	ProcessedAt   int64  `json:"processed_at"`
	FailedCount   int    `json:"failed_count,omitempty"`
	NextRetryAt   int64  `json:"next_retry_at,omitempty"`
	LastError     string `json:"last_error,omitempty"`
}

func (fp directoryMonitorFileFingerprint) isFailureBackoff() bool {
	return fp.FailedCount > 0 || fp.NextRetryAt > 0
}

func (fp directoryMonitorFileFingerprint) isSettledSuccess() bool {
	return !fp.isFailureBackoff()
}

// directoryMonitorFailureBackoff 返回第 failedCount 次失败对应的指数退避时长（2m -> 8m -> 30m -> 2h -> 12h 封顶）。
func directoryMonitorFailureBackoff(failedCount int) time.Duration {
	if failedCount <= 1 {
		return directoryMonitorFailureBackoffSteps[0]
	}
	idx := failedCount - 1
	if idx >= len(directoryMonitorFailureBackoffSteps) {
		idx = len(directoryMonitorFailureBackoffSteps) - 1
	}
	return directoryMonitorFailureBackoffSteps[idx]
}

// truncateDirectoryMonitorError 修整错误信息空白并按 rune 安全截断，保证 UTF-8 完整并防止状态 JSON 膨胀。
func truncateDirectoryMonitorError(raw string, maxRunes int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || maxRunes <= 0 {
		return ""
	}
	runes := []rune(trimmed)
	if len(runes) <= maxRunes {
		return trimmed
	}
	if maxRunes == 1 {
		return string(runes[:1])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func buildDirectoryMonitorFailureFingerprint(
	candPath string,
	size, mtimeNano int64,
	priorFP directoryMonitorFileFingerprint,
	hasPrior bool,
	now time.Time,
	errMsg string,
) directoryMonitorFileFingerprint {
	nextFailedCount := 1
	if hasPrior && priorFP.Size == size && priorFP.MtimeUnixNano == mtimeNano && priorFP.FailedCount > 0 {
		nextFailedCount = priorFP.FailedCount + 1
	}
	backoff := directoryMonitorFailureBackoff(nextFailedCount)
	return directoryMonitorFileFingerprint{
		Path:          candPath,
		Size:          size,
		MtimeUnixNano: mtimeNano,
		ProcessedAt:   now.Unix(),
		FailedCount:   nextFailedCount,
		NextRetryAt:   now.Add(backoff).Unix(),
		LastError:     truncateDirectoryMonitorError(errMsg, directoryMonitorMaxLastErrorRunes),
	}
}

type directoryMonitorOptions struct {
	NowFn        func() time.Time
	StableWindow time.Duration
	OnOutcome    func(scheduler.JobOutcome)
	StatFn       func(string) (os.FileInfo, error)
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

type directoryMonitorStateStore struct {
	// loadMu 串行冷启动首次从 DB 读取，绝不与 memMu 交叉嵌套，避免 DB IO 阻塞内存读写
	loadMu sync.Mutex

	// memMu 仅保护内存状态快照与单调版本号（纯内存微秒级临界区，严禁持锁执行 os.Stat / DB / JSON IO）
	memMu  sync.RWMutex
	loaded bool
	gen    uint64
	state  map[string]directoryMonitorFileFingerprint

	// persistMu 串行化落盘写库并与 memMu 解耦，通过 gen/lastSavedGen 自动合并高并发写盘
	persistMu    sync.Mutex
	lastSavedGen uint64
}

var (
	directoryMonitorInFlightMu sync.Mutex
	directoryMonitorInFlight   = make(map[string]struct{})

	directoryMonitorStoresMu sync.Mutex
	directoryMonitorStores   = make(map[*db.DB]*directoryMonitorStateStore)

	// directoryMonitorJSONDecodeCount 统计目录监控状态 JSON 反序列化次数（用于验证 O(N+M) 消除 O(N×M) 放大）
	directoryMonitorJSONDecodeCount atomic.Int64
)

func getDirectoryMonitorStateStore(database *db.DB) *directoryMonitorStateStore {
	if database == nil {
		return nil
	}
	directoryMonitorStoresMu.Lock()
	defer directoryMonitorStoresMu.Unlock()
	if s, ok := directoryMonitorStores[database]; ok {
		return s
	}
	s := &directoryMonitorStateStore{
		state: make(map[string]directoryMonitorFileFingerprint),
	}
	directoryMonitorStores[database] = s
	return s
}

func (s *directoryMonitorStateStore) ensureLoaded(ctx context.Context, database *db.DB) error {
	if s == nil || database == nil {
		return nil
	}
	s.memMu.RLock()
	if s.loaded {
		s.memMu.RUnlock()
		return nil
	}
	s.memMu.RUnlock()

	s.loadMu.Lock()
	defer s.loadMu.Unlock()

	s.memMu.RLock()
	if s.loaded {
		s.memMu.RUnlock()
		return nil
	}
	s.memMu.RUnlock()

	// 在 memMu 锁外执行数据库读取与 JSON 反序列化，避免阻塞并发回调；
	// 遇到 ctx 取消或 DB 读取失败时绝不置 loaded=true，防止不完整内存快照覆写历史指纹。
	diskState, err := loadDirectoryMonitorState(ctx, database)
	if err != nil {
		return err
	}

	s.memMu.Lock()
	if !s.loaded {
		if len(s.state) == 0 {
			s.state = diskState
		} else {
			for k, v := range diskState {
				if _, exists := s.state[k]; !exists {
					s.state[k] = v
				}
			}
		}
		s.loaded = true
	}
	s.memMu.Unlock()
	return nil
}

func (s *directoryMonitorStateStore) snapshot(ctx context.Context, database *db.DB) (map[string]directoryMonitorFileFingerprint, error) {
	if s == nil || database == nil {
		return make(map[string]directoryMonitorFileFingerprint), nil
	}
	if err := s.ensureLoaded(ctx, database); err != nil {
		return nil, err
	}
	s.memMu.RLock()
	out := make(map[string]directoryMonitorFileFingerprint, len(s.state))
	for k, v := range s.state {
		out[k] = v
	}
	s.memMu.RUnlock()
	return out, nil
}

func (s *directoryMonitorStateStore) lookup(ctx context.Context, database *db.DB, key string) (directoryMonitorFileFingerprint, bool, error) {
	if s == nil || database == nil {
		return directoryMonitorFileFingerprint{}, false, nil
	}
	if err := s.ensureLoaded(ctx, database); err != nil {
		return directoryMonitorFileFingerprint{}, false, err
	}
	s.memMu.RLock()
	fp, ok := s.state[key]
	s.memMu.RUnlock()
	return fp, ok, nil
}

func (s *directoryMonitorStateStore) persistLatest(ctx context.Context, database *db.DB, targetGen uint64) error {
	if s == nil || database == nil {
		return nil
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	if err := s.ensureLoaded(ctx, database); err != nil {
		return err
	}

	if s.lastSavedGen >= targetGen {
		return nil
	}

	s.memMu.RLock()
	if !s.loaded {
		s.memMu.RUnlock()
		return errors.New("目录监控状态尚未完成初始加载，禁止落盘覆写历史指纹")
	}
	snapGen := s.gen
	snap := make(map[string]directoryMonitorFileFingerprint, len(s.state))
	for k, v := range s.state {
		snap[k] = v
	}
	s.memMu.RUnlock()

	if s.lastSavedGen >= snapGen {
		return nil
	}
	if err := saveDirectoryMonitorState(ctx, database, snap); err != nil {
		return err
	}
	s.lastSavedGen = snapGen
	return nil
}

func snapshotDirectoryMonitorState(ctx context.Context, database *db.DB) (map[string]directoryMonitorFileFingerprint, error) {
	return getDirectoryMonitorStateStore(database).snapshot(ctx, database)
}

func lookupDirectoryMonitorState(ctx context.Context, database *db.DB, key string) (directoryMonitorFileFingerprint, bool, error) {
	return getDirectoryMonitorStateStore(database).lookup(ctx, database, key)
}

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
	store := getDirectoryMonitorStateStore(database)
	if err := store.ensureLoaded(ctx, database); err != nil {
		return err
	}

	store.memMu.Lock()
	changed := fn(store.state)
	var targetGen uint64
	if changed {
		trimDirectoryMonitorState(store.state, maxDirectoryMonitorStateEntries)
		store.gen++
		targetGen = store.gen
	}
	store.memMu.Unlock()

	if !changed {
		return nil
	}
	return store.persistLatest(ctx, database, targetGen)
}

// isContradictoryDirectoryMonitorFingerprint 判断单条目录监控指纹是否自相矛盾：
// 正常文件只能先写入再被目录监控处理（mtime <= processed_at + 容差）；
// 若 processed_at > 0 且 mtime 明显晚于 processed_at + 容差，说明该指纹无效，应自愈清理以恢复重整。
// 对处于失败退避态的指纹以及 ProcessedAt <= 0 的旧数据或零值不触发清理，严防误伤退避状态与存量文件。
func isContradictoryDirectoryMonitorFingerprint(fp directoryMonitorFileFingerprint) bool {
	if fp.isFailureBackoff() {
		return false
	}
	if fp.ProcessedAt <= 0 || fp.MtimeUnixNano <= 0 {
		return false
	}
	maxAllowedMtime := time.Unix(fp.ProcessedAt, 0).Add(directoryMonitorContradictionSkewTolerance).UnixNano()
	return fp.MtimeUnixNano > maxAllowedMtime
}

type directoryMonitorStateForgetter struct {
	db          *db.DB
	u115Monitor *u115DirectoryMonitor
}

func newDirectoryMonitorStateForgetter(database *db.DB) *directoryMonitorStateForgetter {
	if database == nil {
		return nil
	}
	return &directoryMonitorStateForgetter{db: database}
}

func (f *directoryMonitorStateForgetter) WithU115Monitor(m *u115DirectoryMonitor) *directoryMonitorStateForgetter {
	if f == nil {
		return nil
	}
	f.u115Monitor = m
	return f
}

func (f *directoryMonitorStateForgetter) ForgetProcessedPaths(ctx context.Context, paths []string) error {
	return f.ForgetProcessedHints(ctx, paths, nil, nil)
}

func (f *directoryMonitorStateForgetter) ForgetProcessedHints(ctx context.Context, paths, fileIDs, pickCodes []string) error {
	if f == nil || f.db == nil || (len(paths) == 0 && len(fileIDs) == 0 && len(pickCodes) == 0) {
		return nil
	}
	seen := make(map[string]struct{}, len(paths)*2)
	keys := make([]string, 0, len(paths)*2)
	addKey := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		for _, cand := range []string{
			db.NormalizeTransferSrcKey(trimmed),
			db.NormalizeTransferSrcKey(filepath.Clean(trimmed)),
		} {
			if cand == "" {
				continue
			}
			if _, dup := seen[cand]; dup {
				continue
			}
			seen[cand] = struct{}{}
			keys = append(keys, cand)
		}
	}
	for _, p := range paths {
		addKey(p)
	}
	var localErr error
	if len(keys) > 0 {
		localErr = mutateDirectoryMonitorState(ctx, f.db, func(state map[string]directoryMonitorFileFingerprint) bool {
			changed := false
			for _, k := range keys {
				if _, ok := state[k]; ok {
					delete(state, k)
					changed = true
				}
			}
			return changed
		})
	}
	u115Err := getU115MonitorStateStore(f.db).forgetProcessedEntries(ctx, f.db, paths, fileIDs, pickCodes)
	if f.u115Monitor != nil {
		f.u115Monitor.forgetRecentSelfOps(paths, fileIDs, pickCodes)
	}
	return errors.Join(localErr, u115Err)
}

func (f *directoryMonitorStateForgetter) ClearProcessedState(ctx context.Context) error {
	if f == nil || f.db == nil {
		return nil
	}
	localErr := mutateDirectoryMonitorState(ctx, f.db, func(state map[string]directoryMonitorFileFingerprint) bool {
		if len(state) == 0 {
			return false
		}
		clear(state)
		return true
	})
	u115Err := getU115MonitorStateStore(f.db).clear(ctx, f.db)
	if f.u115Monitor != nil {
		f.u115Monitor.clearRecentSelfOps()
	}
	return errors.Join(localErr, u115Err)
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
	u115Res, u115Err := runU115DirectoryMonitorTick(ctx, deps, scheduler.IsManualTrigger(ctx))
	if len(plan.ScanRoots) == 0 {
		if !u115Res.HasRules {
			emitOutcome(scheduler.JobOutcome{
				Changed: false,
				Summary: "未配置启用的本地目录监控规则，跳过扫描",
			})
			if report != nil {
				report(100, "目录监控整理完成", nil)
			}
			return u115Err
		}
		var parts []string
		if u115Res.Stats.Processed > 0 {
			parts = append(parts, fmt.Sprintf("115 云盘入库 %d 个文件", u115Res.Stats.Processed))
		}
		if u115Res.Stats.Excluded > 0 {
			parts = append(parts, fmt.Sprintf("屏蔽/过滤 %d 个", u115Res.Stats.Excluded))
		}
		if u115Res.Stats.Deferred > 0 {
			parts = append(parts, fmt.Sprintf("风控暂缓 %d 个", u115Res.Stats.Deferred))
		}
		if u115Res.Stats.PendingLeft > 0 && u115Res.Stats.Deferred == 0 {
			parts = append(parts, fmt.Sprintf("等待稳定 %d 项", u115Res.Stats.PendingLeft))
		}
		if u115Res.Stats.Failed > 0 {
			parts = append(parts, fmt.Sprintf("失败 %d 个", u115Res.Stats.Failed))
		}
		summary := "目录监控 0 变更"
		if len(parts) > 0 {
			summary = "目录监控：" + strings.Join(parts, "，")
		}
		emitOutcome(scheduler.JobOutcome{
			Changed: u115Res.Stats.Processed > 0,
			Summary: summary,
			Metrics: map[string]any{
				"count":        u115Res.Stats.Processed,
				"u115_count":   u115Res.Stats.Processed,
				"excluded":     u115Res.Stats.Excluded,
				"deferred":     u115Res.Stats.Deferred,
				"pending_left": u115Res.Stats.PendingLeft,
				"failed":       u115Res.Stats.Failed,
			},
		})
		if report != nil {
			report(100, summary, nil)
		}
		return u115Err
	}

	// 单次读取内存状态快照（冷启动至多 1 次 DB 加载与 JSON 反序列化，热态零反序列化），
	// 后续写回全部走 mutateDirectoryMonitorState 在内存锁外增量落盘；加载失败必须 Fail-Closed 中止本轮扫描。
	initialState, snapErr := snapshotDirectoryMonitorState(ctx, deps.DB)
	if snapErr != nil {
		if deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "目录监控加载已处理状态失败，Fail-Closed 中止本轮扫描以防重复整理", "error", snapErr.Error())
		}
		emitOutcome(scheduler.JobOutcome{
			Changed: false,
			Summary: "目录监控状态加载失败，已中止本轮扫描",
		})
		if report != nil {
			report(100, "目录监控状态加载失败，已中止本轮扫描", nil)
		}
		return fmt.Errorf("目录监控加载已处理状态失败: %w", snapErr)
	}

	// 轻量自愈：清理自相矛盾的持久化指纹（ProcessedAt > 0 且 MtimeUnixNano 明显晚于 ProcessedAt + 容差），
	// 使异常污染的指纹在下次扫描时自动恢复整理；对 ProcessedAt <= 0 的旧数据不触发自愈。
	if len(initialState) > 0 {
		var contradictory map[string]directoryMonitorFileFingerprint
		for k, fp := range initialState {
			if isContradictoryDirectoryMonitorFingerprint(fp) {
				if contradictory == nil {
					contradictory = make(map[string]directoryMonitorFileFingerprint)
				}
				contradictory[k] = fp
				delete(initialState, k)
			}
		}
		if len(contradictory) > 0 {
			if deps.Logger != nil {
				deps.Logger.InfoContext(ctx, "目录监控：检测到自相矛盾的历史指纹，已自动清理以恢复扫描", "count", len(contradictory))
			}
			_ = mutateDirectoryMonitorState(ctx, deps.DB, func(latest map[string]directoryMonitorFileFingerprint) bool {
				changed := false
				for k, badFP := range contradictory {
					if cur, ok := latest[k]; ok && cur == badFP {
						delete(latest, k)
						changed = true
					}
				}
				return changed
			})
		}
	}

	excludeMatcher := chain.LoadTransferExcludeMatcher(ctx, deps.DB, asSlogLogger(deps.Logger))

	type candidateFile struct {
		path        string
		scanRoot    string
		stateKey    string
		size        int64
		mtime       int64
		hadState    bool
		isBlurayDir bool
		fromVideoTS bool
	}
	var (
		candidates         []candidateFile
		candidateIdxByKey  = make(map[string]int)
		seenExistingKeys   = make(map[string]struct{}, len(initialState))
		backoffSkippedKeys = make(map[string]struct{})
		existingRoots      []string
		unstableSkipped    int
		backoffSkipped     int
		excludedSkipped    int
		untrackedCandPaths []string
	)

	addCandidate := func(cleanPath, scanRoot string, size, mtimeNano int64, isBlurayDir, fromVideoTS bool) {
		stateKey := db.NormalizeTransferSrcKey(cleanPath)
		seenExistingKeys[stateKey] = struct{}{}
		fp, exists := initialState[stateKey]
		if exists && fp.Size == size && fp.MtimeUnixNano == mtimeNano {
			if fp.isSettledSuccess() {
				return
			}
			if fp.NextRetryAt > nowFn().Unix() {
				if _, counted := backoffSkippedKeys[stateKey]; !counted {
					backoffSkippedKeys[stateKey] = struct{}{}
					backoffSkipped++
				}
				return
			}
		}
		if prevIdx, dup := candidateIdxByKey[stateKey]; dup {
			// 嵌套 download_path 时同轮去重，并优先保留更长前缀（更具体）的 scanRoot
			if len(scanRoot) > len(candidates[prevIdx].scanRoot) {
				candidates[prevIdx].scanRoot = scanRoot
			}
			return
		}
		candidateIdxByKey[stateKey] = len(candidates)
		candidates = append(candidates, candidateFile{
			path:        cleanPath,
			scanRoot:    scanRoot,
			stateKey:    stateKey,
			size:        size,
			mtime:       mtimeNano,
			hadState:    exists,
			isBlurayDir: isBlurayDir,
			fromVideoTS: fromVideoTS,
		})
		if !exists {
			untrackedCandPaths = append(untrackedCandPaths, cleanPath)
		}
	}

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
		if chain.IsLocalBlurayDir(scanRoot) {
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "监控根目录本身是蓝光 BDMV 原盘目录，已跳过扫描以防拆散入库", "dir", scanRoot)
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
					// BDMV 蓝光原盘目录：整盘校验稳定性与屏蔽词并入队，绝不穿透 BDMV/STREAM 拆散 m2ts
					if chain.IsLocalBlurayDir(cleanPath) {
						if matched, rule := excludeMatcher.Match(cleanPath, scanRoot); matched {
							excludedSkipped++
							if deps.Logger != nil {
								deps.Logger.InfoContext(ctx, "目录监控命中整理屏蔽词，跳过蓝光原盘",
									"dir", filepath.Base(cleanPath), "path", cleanPath, "rule", rule)
							}
							return filepath.SkipDir
						}
						bdSize, bdMaxMtime, stable, hasIncomplete := inspectMonitorBlurayDir(cleanPath, nowFn(), stableWindow)
						if hasIncomplete || !stable {
							unstableSkipped++
							return filepath.SkipDir
						}
						if bdSize <= 0 {
							return filepath.SkipDir
						}
						addCandidate(cleanPath, scanRoot, bdSize, bdMaxMtime, true, false)
						return filepath.SkipDir
					}
					// DVD VIDEO_TS 原盘目录：仅收纳主正片（自动剔除 VIDEO_TS.VOB / VTS_XX_0.VOB 菜单）并跳过内部穿透
					if strings.EqualFold(name, "VIDEO_TS") {
						mainVOBs := chain.CollectLocalVideoFilesForMedia(cleanPath, domain.MediaTypeUnknown)
						for _, vobPath := range mainVOBs {
							cleanVOB := filepath.Clean(vobPath)
							vobName := filepath.Base(cleanVOB)
							if isIncompleteOrHiddenMonitorFile(vobName) {
								continue
							}
							if matched, rule := excludeMatcher.Match(cleanVOB, scanRoot); matched {
								excludedSkipped++
								if deps.Logger != nil {
									deps.Logger.InfoContext(ctx, "目录监控命中整理屏蔽词，跳过 DVD 主片",
										"file", vobName, "path", cleanVOB, "rule", rule)
								}
								continue
							}
							vInfo, verr := os.Stat(cleanVOB)
							if verr != nil || vInfo.IsDir() || vInfo.Size() <= 0 {
								continue
							}
							if nowFn().Sub(vInfo.ModTime()) < stableWindow {
								unstableSkipped++
								continue
							}
							addCandidate(cleanVOB, scanRoot, vInfo.Size(), vInfo.ModTime().UnixNano(), false, true)
						}
						return filepath.SkipDir
					}
					// 防御孤立/损坏的游离 BDMV 或 CERTIFICATE 目录穿透拆散
					if strings.EqualFold(name, "BDMV") || strings.EqualFold(name, "CERTIFICATE") {
						return filepath.SkipDir
					}
				}
				return nil
			}

			if isIncompleteOrHiddenMonitorFile(name) || !isSupportedLocalMonitorMediaFile(cleanPath) {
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

			addCandidate(cleanPath, scanRoot, info.Size(), info.ModTime().UnixNano(), false, false)
			return nil
		})
		if walkErr != nil && !errors.Is(walkErr, context.Canceled) && !errors.Is(walkErr, context.DeadlineExceeded) && deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "遍历目录监控路径异常", "dir", scanRoot, "error", walkErr.Error())
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	// 统一对非 BDMV/VIDEO_TS 的普通候选执行内置噪音过滤（Sample/Menu/NCOP/NCED/PV/Preview）与用户整理屏蔽词过滤
	if len(candidates) > 0 {
		regularByRoot := make(map[string][]string)
		for _, cand := range candidates {
			if !cand.isBlurayDir && !cand.fromVideoTS {
				regularByRoot[cand.scanRoot] = append(regularByRoot[cand.scanRoot], cand.path)
			}
		}
		featureKept := make(map[string]struct{}, len(candidates))
		for root, paths := range regularByRoot {
			for _, kp := range chain.FilterFeatureVideoFiles(paths, root) {
				featureKept[kp] = struct{}{}
			}
		}
		filteredCands := make([]candidateFile, 0, len(candidates))
		untrackedCandPaths = untrackedCandPaths[:0]
		for _, cand := range candidates {
			if !cand.isBlurayDir && !cand.fromVideoTS {
				if _, ok := featureKept[cand.path]; !ok {
					excludedSkipped++
					if deps.Logger != nil {
						deps.Logger.DebugContext(ctx, "目录监控过滤内置噪音视频文件", "file", filepath.Base(cand.path), "path", cand.path)
					}
					continue
				}
				if matched, rule := excludeMatcher.Match(cand.path, cand.scanRoot); matched {
					excludedSkipped++
					if deps.Logger != nil {
						deps.Logger.InfoContext(ctx, "目录监控命中整理屏蔽词，已跳过文件",
							"file", filepath.Base(cand.path), "path", cand.path, "rule", rule)
					}
					continue
				}
			}
			filteredCands = append(filteredCands, cand)
			if !cand.hadState {
				untrackedCandPaths = append(untrackedCandPaths, cand.path)
			}
		}
		candidates = filteredCands
	}

	// 自动裁剪已不存在的旧记录：
	// 阶段 1 在完全无锁状态下对未在本轮扫描确认存活的条目执行 os.Stat（避免阻塞异步上传完成回调）；
	// 阶段 2 仅持纯内存锁做 CAS 差量删除（若期间被并发写入刷新了指纹则保留），再在内存锁外落盘。
	if len(existingRoots) > 0 && len(initialState) > 0 {
		missingEntries := collectMissingDirectoryMonitorEntries(initialState, existingRoots, seenExistingKeys, opts.StatFn)
		if len(missingEntries) > 0 {
			_ = mutateDirectoryMonitorState(ctx, deps.DB, func(latest map[string]directoryMonitorFileFingerprint) bool {
				changed := false
				for k, staleFP := range missingEntries {
					if cur, ok := latest[k]; ok && cur == staleFP {
						delete(latest, k)
						changed = true
					}
				}
				return changed
			})
		}
	}

	// 平滑兼容已有 transferhistory 成功记录：仅对首次进入状态表（!hadState）且存在有效历史成功时间、
	// 同时满足 cand.mtime <= histAt + 时钟容差的候选文件补录指纹并跳过；
	// 若文件 mtime 明显晚于历史成功记录时间（重新下载/覆盖同名文件），不得补录当前指纹跳过，必须进入本轮重整。
	// 查询失败必须 Fail-Closed 中止本轮扫描。
	if len(untrackedCandPaths) > 0 {
		succeededSrcTimes, herr := deps.DB.FindSucceededTransferSrcLatestTimes(ctx, untrackedCandPaths)
		if herr != nil {
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "目录监控查询历史成功记录失败，Fail-Closed 中止本轮扫描以防重复整理", "error", herr.Error())
			}
			emitOutcome(scheduler.JobOutcome{
				Changed: false,
				Summary: "目录监控历史状态校验失败，已中止本轮扫描",
			})
			if report != nil {
				report(100, "目录监控历史状态校验失败，已中止本轮扫描", nil)
			}
			return fmt.Errorf("目录监控查询历史成功记录失败: %w", herr)
		}
		if len(succeededSrcTimes) > 0 {
			backfill := make(map[string]directoryMonitorFileFingerprint)
			filtered := make([]candidateFile, 0, len(candidates))
			nowUnix := nowFn().Unix()
			for _, cand := range candidates {
				if !cand.hadState {
					if histAt, ok := succeededSrcTimes[cand.stateKey]; ok && !histAt.IsZero() {
						if cand.mtime <= histAt.Add(directoryMonitorBackfillSkewTolerance).UnixNano() {
							backfill[cand.stateKey] = directoryMonitorFileFingerprint{
								Path:          cand.path,
								Size:          cand.size,
								MtimeUnixNano: cand.mtime,
								ProcessedAt:   nowUnix,
							}
							continue
						}
						if deps.Logger != nil {
							deps.Logger.InfoContext(ctx, "目录监控：源文件比历史成功记录更新，重新触发整理",
								"file", filepath.Base(cand.path),
								"file_mtime", time.Unix(0, cand.mtime).Format("2006-01-02 15:04:05"),
								"history_ok_at", histAt.Format("2006-01-02 15:04:05"),
							)
						}
					}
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
		}
	}

	if len(candidates) == 0 {
		totalTransferred := u115Res.Stats.Processed
		totalExcluded := excludedSkipped + u115Res.Stats.Excluded
		totalDeferred := u115Res.Stats.Deferred
		totalFailed := u115Res.Stats.Failed
		summary := "目录监控 0 变更"
		if totalTransferred > 0 || totalDeferred > 0 || totalFailed > 0 {
			var parts []string
			if totalTransferred > 0 {
				parts = append(parts, fmt.Sprintf("入库 %d 个文件", totalTransferred))
			}
			if unstableSkipped > 0 {
				parts = append(parts, fmt.Sprintf("跳过未稳定 %d 个", unstableSkipped))
			}
			if backoffSkipped > 0 {
				parts = append(parts, fmt.Sprintf("失败退避跳过 %d 个", backoffSkipped))
			}
			if totalExcluded > 0 {
				parts = append(parts, fmt.Sprintf("屏蔽/过滤 %d 个", totalExcluded))
			}
			if totalDeferred > 0 {
				parts = append(parts, fmt.Sprintf("风控暂缓 %d 个", totalDeferred))
			}
			if totalFailed > 0 {
				parts = append(parts, fmt.Sprintf("失败 %d 个", totalFailed))
			}
			summary = "目录监控：" + strings.Join(parts, "，")
		} else if backoffSkipped > 0 && unstableSkipped > 0 {
			summary = fmt.Sprintf("目录监控：失败退避跳过 %d 个，跳过未稳定 %d 个", backoffSkipped, unstableSkipped)
		} else if backoffSkipped > 0 {
			summary = fmt.Sprintf("目录监控暂跳过 %d 个失败退避中文件", backoffSkipped)
		} else if unstableSkipped > 0 {
			summary = fmt.Sprintf("目录监控暂跳过 %d 个写入未稳定文件", unstableSkipped)
		} else if totalExcluded > 0 {
			summary = fmt.Sprintf("目录监控 0 变更（屏蔽/过滤 %d 个）", totalExcluded)
		}
		if backoffSkipped > 0 && deps.Logger != nil {
			deps.Logger.InfoContext(ctx, summary,
				"backoff_skipped", backoffSkipped,
				"unstable", unstableSkipped,
				"excluded", totalExcluded,
			)
		}
		emitOutcome(scheduler.JobOutcome{
			Changed: totalTransferred > 0,
			Summary: summary,
			Metrics: map[string]any{
				"count":           totalTransferred,
				"u115_count":      u115Res.Stats.Processed,
				"unstable":        unstableSkipped,
				"backoff_skipped": backoffSkipped,
				"excluded":        totalExcluded,
				"deferred":        totalDeferred,
				"failed":          totalFailed,
			},
		})
		if report != nil {
			report(100, summary, nil)
		}
		return u115Err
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
	var movedCandidates []chain.MovedSrcCandidate
	var stateAbortErr error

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

			// O(1) 内存快照快速复查最新状态（零 DB 读取、零 JSON 反序列化），避免并发轮次或异步回调刚落盘指纹后重复整理
			latestFP, existsNow, lerr := lookupDirectoryMonitorState(ctx, deps.DB, cand.stateKey)
			if lerr != nil {
				stateAbortErr = fmt.Errorf("目录监控复查文件状态失败: %w", lerr)
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "目录监控复查文件状态失败，Fail-Closed 中止本轮剩余扫描", "file", filepath.Base(cand.path), "error", lerr.Error())
				}
				return
			}
			priorFailedCount := 0
			if existsNow && latestFP.Size == cand.size && latestFP.MtimeUnixNano == cand.mtime {
				if latestFP.isSettledSuccess() {
					return
				}
				if latestFP.NextRetryAt > nowFn().Unix() {
					if _, counted := backoffSkippedKeys[cand.stateKey]; !counted {
						backoffSkippedKeys[cand.stateKey] = struct{}{}
						backoffSkipped++
					}
					return
				}
				priorFailedCount = latestFP.FailedCount
			}
			recordSyncFailure := func(errMsg string) directoryMonitorFileFingerprint {
				failedFP := buildDirectoryMonitorFailureFingerprint(
					cand.path, cand.size, cand.mtime,
					latestFP, existsNow, nowFn(), errMsg,
				)
				newProcessedFPs[cand.stateKey] = failedFP
				return failedFP
			}

			dirChain := buildDirChainUnderMonitorRoot(cand.path, cand.scanRoot)
			baseName := filepath.Base(cand.path)
			recogTitle := baseName
			discPartHint := ""
			// 多碟蓝光原盘子目录为纯盘号名（如 Disc 1 / Vol 2）且位于合集父目录下时，以合集父目录作为主识别标题并保留盘号
			if cand.isBlurayDir {
				if normDisc := chain.NormalizeBlurayDiscFolder(baseName); normDisc != "" && len(baseName) <= 16 {
					discPartHint = normDisc
					parentDir := filepath.Clean(filepath.Dir(cand.path))
					if parentDir != filepath.Clean(cand.scanRoot) && parentDir != "." && parentDir != "/" {
						recogTitle = filepath.Base(parentDir)
						dirChain = buildDirChainUnderMonitorRoot(parentDir, cand.scanRoot)
					}
				}
			}
			var (
				parsed *domain.ParsedMedia
				media  *domain.MediaInfo
			)
			if deps.MediaChain != nil {
				parsed, media, _ = deps.MediaChain.Recognize(ctx, recogTitle, "", dirChain, !cand.isBlurayDir)
			} else if deps.Recognizer != nil {
				parsed, _ = deps.Recognizer.Parse(ctx, recogTitle, "", dirChain, !cand.isBlurayDir)
			}
			if parsed == nil {
				parsed = metainfo.ParsePath(cand.path)
			}
			if parsed == nil {
				failedFiles++
				failedFP := recordSyncFailure("无法解析视频文件名")
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "目录监控无法解析视频文件名，跳过",
						"file", baseName,
						"failed_count", failedFP.FailedCount,
						"next_retry_at", time.Unix(failedFP.NextRetryAt, 0).Format("2006-01-02 15:04:05"),
					)
				}
				return
			}
			if cand.isBlurayDir {
				if strings.TrimSpace(parsed.Part) == "" {
					if discPartHint != "" {
						parsed.Part = discPartHint
					} else if part := extractDiscPartFromRelPath(cand.path, cand.scanRoot); part != "" {
						parsed.Part = part
					}
				}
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

			remapInvoker := deps.EpisodeRemapHooks
			if remapInvoker == nil && deps.TransferChain != nil {
				remapInvoker = deps.TransferChain.EpisodeRemapHook()
			}
			if remapInvoker != nil {
				parsed, _ = chain.ApplyTransferEpisodeRemap(
					ctx,
					remapInvoker,
					cand.path,
					"",
					parsed,
					media,
					0,
					nil,
					strings.TrimSpace(parsed.EpisodeGroup),
				)
			}

			season := 0
			hasSeason := false
			if parsed.BeginSeason != nil {
				season = *parsed.BeginSeason
				hasSeason = true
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

			dirRule := resolveDirectoryRuleForStorageMediaSource(ctx, deps.DB, "local", cand.path, media.Type, mediaCat, localRoot)
			// 严禁本地 .strm 索引文件触发上传云盘或二次生成 .strm
			if chain.IsStrmExt(filepath.Ext(cand.path)) &&
				(isCloudStorageLabel(dirRule.DestStorage) || chain.IsCloudTransferMode(dirRule.Mode)) {
				excludedSkipped++
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "目录监控跳过本地 .strm 文件：目标为云盘存储，禁止二次上传或重复生成 .strm",
						"file", baseName, "path", cand.path, "dest_storage", dirRule.DestStorage, "mode", string(dirRule.Mode))
				}
				return
			}
			relPath, rerr := buildStandardMediaRelPathWithFlags(ctx, deps.DB, deps.CategoryMatcher, parsed, media, cand.path, dirRule.HasFolderFlags, dirRule.UseTypeFolder, dirRule.UseCatFolder, deps.RenameHooks)
			if rerr != nil {
				failedFiles++
				failedFP := recordSyncFailure(rerr.Error())
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "目录监控渲染标准整理路径失败，跳过文件",
						"file", baseName,
						"failed_count", failedFP.FailedCount,
						"next_retry_at", time.Unix(failedFP.NextRetryAt, 0).Format("2006-01-02 15:04:05"),
						"error", rerr.Error(),
					)
				}
				return
			}
			if cand.isBlurayDir {
				discTotal := countSiblingBlurayDirsForMonitor(cand.path, cand.scanRoot)
				bdRel, berr := chain.BuildBlurayTargetRelPath(relPath, media.Type, parsed.Part, discTotal, cand.path)
				if berr != nil {
					failedFiles++
					failedFP := recordSyncFailure(berr.Error())
					if deps.Logger != nil {
						deps.Logger.WarnContext(ctx, "目录监控构建 BDMV 原盘目标目录失败，跳过",
							"dir", baseName,
							"failed_count", failedFP.FailedCount,
							"next_retry_at", time.Unix(failedFP.NextRetryAt, 0).Format("2006-01-02 15:04:05"),
							"error", berr.Error(),
						)
					}
					return
				}
				relPath = bdRel
			}
			relPath = ensureUniqueBatchRelPath(relPath, usedBatchRelPaths, cand.path, cand.scanRoot)
			var companions []chain.CompanionFile
			if !cand.isBlurayDir {
				companions = chain.CollectLocalCompanionFiles(cand.path, cand.scanRoot, relPath.Base(), usedBatchCompanions)
			}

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
			dirRuleCopy := dirRule
			mediaTypeCopy := domain.MediaTypeUnknown
			if media != nil {
				mediaTypeCopy = media.Type
			}
			out, terr := deps.TransferChain.Execute(ctx, chain.TransferTask{
				SrcStorage:            "local",
				SrcPath:               cand.path,
				DestStorage:           dirRule.DestStorage,
				DestRoot:              dirRule.DestRoot,
				StorageSlug:           targetSlug,
				MediaRelPath:          relPath,
				Mode:                  dirRule.Mode,
				DeleteSource:          dirRule.DeleteSource,
				SourceRoot:            dirRule.SourceRoot,
				Scraping:              dirRule.Scraping,
				SuppressFailureNotify: priorFailedCount > 0,
				OverwriteMode:         dirRule.OverwriteMode,
				CompanionFiles:        companions,
				Media:                 media,
				Parsed:                parsed,
				Season:                season,
				HasSeason:             hasSeason,
				Episodes:              episodes,
				EpisodeGroup:          strings.TrimSpace(parsed.EpisodeGroup),
				FileSize:              cand.size,
				TransferSource:        "organize",
				AsyncUpload:           true,
				OnAsyncComplete: func(cbCtx context.Context, asyncOut *chain.TransferOutcome, asyncErr error) {
					if asyncErr == nil && asyncOut != nil && asyncOut.Status {
						if deps.DB != nil {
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
						if !asyncOut.Skipped && dirRuleCopy.DeleteSource && deps.Downloader != nil {
							srcRoot := strings.TrimSpace(dirRuleCopy.SourceRoot)
							if srcRoot == "" {
								srcRoot = candCopy.scanRoot
							}
							tryAutoDeleteMovedTorrentsBySrcPaths(cbCtx, deps, []chain.MovedSrcCandidate{
								{
									SrcPath:      candCopy.path,
									CloudSuccess: true,
									SourceRoot:   srcRoot,
									BoundType:    mediaTypeCopy,
								},
							}, localRoot, true)
						}
						return
					}
					if asyncErr != nil {
						isShutdownOrCancel := errors.Is(asyncErr, chain.ErrTransferChainClosed) ||
							errors.Is(asyncErr, context.Canceled) ||
							(cbCtx != nil && cbCtx.Err() != nil) ||
							(deps.TransferChain != nil && deps.TransferChain.IsClosing())
						if !isShutdownOrCancel && deps.DB != nil {
							now := nowFn()
							var recordedFP directoryMonitorFileFingerprint
							_ = mutateDirectoryMonitorState(cbCtx, deps.DB, func(latest map[string]directoryMonitorFileFingerprint) bool {
								cur, hasCur := latest[candCopy.stateKey]
								if hasCur && cur.Size == candCopy.size && cur.MtimeUnixNano == candCopy.mtime && cur.isSettledSuccess() {
									return false
								}
								if hasCur && (cur.Size != candCopy.size || cur.MtimeUnixNano != candCopy.mtime) && cur.ProcessedAt > now.Unix() {
									return false
								}
								recordedFP = buildDirectoryMonitorFailureFingerprint(
									candCopy.path, candCopy.size, candCopy.mtime,
									cur, hasCur, now, asyncErr.Error(),
								)
								latest[candCopy.stateKey] = recordedFP
								return true
							})
							if deps.Logger != nil && recordedFP.FailedCount > 0 {
								deps.Logger.WarnContext(cbCtx, "目录监控异步整理文件失败",
									"file", filepath.Base(candCopy.path),
									"failed_count", recordedFP.FailedCount,
									"next_retry_at", time.Unix(recordedFP.NextRetryAt, 0).Format("2006-01-02 15:04:05"),
									"error", asyncErr.Error(),
								)
							}
						}
					}
				},
			})
			if terr != nil {
				if ctx.Err() != nil || errors.Is(terr, chain.ErrTransferChainClosed) {
					return
				}
				failedFiles++
				failedFP := recordSyncFailure(terr.Error())
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "目录监控整理文件失败",
						"file", filepath.Base(cand.path),
						"failed_count", failedFP.FailedCount,
						"next_retry_at", time.Unix(failedFP.NextRetryAt, 0).Format("2006-01-02 15:04:05"),
						"error", terr.Error(),
					)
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
				if !out.Skipped && deps.Downloader != nil {
					actualMove := dirRule.DeleteSource ||
						(dirRule.Mode == chain.TransferModeLocalMove && (out.ActualMode == "" || out.ActualMode == chain.TransferModeLocalMove))
					if actualMove {
						srcRoot := strings.TrimSpace(dirRule.SourceRoot)
						if srcRoot == "" {
							srcRoot = cand.scanRoot
						}
						destStor := strings.ToLower(strings.TrimSpace(out.DestStorage))
						isCloudOut := isCloudStorageLabel(destStor) || out.CloudUploaded || strings.TrimSpace(out.CloudPath) != ""
						destLocal := ""
						if !isCloudOut {
							destLocal = strings.TrimSpace(out.DestPath)
						}
						movedCandidates = append(movedCandidates, chain.MovedSrcCandidate{
							SrcPath:       cand.path,
							DestLocalPath: destLocal,
							CloudSuccess:  isCloudOut,
							SourceRoot:    srcRoot,
							BoundType:     mediaTypeCopy,
						})
					}
				}
			}
		}()

		if stateAbortErr != nil {
			break
		}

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
	if len(movedCandidates) > 0 && deps.Downloader != nil {
		tryAutoDeleteMovedTorrentsBySrcPaths(context.WithoutCancel(ctx), deps, movedCandidates, localRoot, true)
	}

	if stateAbortErr != nil {
		emitOutcome(scheduler.JobOutcome{
			Changed: transferredFiles > 0 || queuedFiles > 0,
			Summary: "目录监控状态复查失败，已中止本轮扫描",
		})
		if report != nil {
			report(100, "目录监控状态复查失败，已中止本轮扫描", nil)
		}
		return stateAbortErr
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if deps.EventBus != nil && transferredFiles > 0 {
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_ = deps.EventBus.WaitIdle(waitCtx)
		cancel()
	}

	totalTransferred := transferredFiles + u115Res.Stats.Processed
	totalExcluded := excludedSkipped + u115Res.Stats.Excluded
	totalDeferred := guardDeferred + u115Res.Stats.Deferred
	totalFailed := failedFiles + u115Res.Stats.Failed

	var summaryParts []string
	if totalTransferred > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("入库 %d 个文件", totalTransferred))
	}
	if queuedFiles > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("排队上传 %d 个文件", queuedFiles))
	}
	if unstableSkipped > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("跳过未稳定 %d 个", unstableSkipped))
	}
	if backoffSkipped > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("失败退避跳过 %d 个", backoffSkipped))
	}
	if totalExcluded > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("屏蔽/过滤 %d 个", totalExcluded))
	}
	if totalDeferred > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("风控暂缓 %d 个", totalDeferred))
	}
	if totalFailed > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("失败 %d 个", totalFailed))
	}
	summary := "目录监控 0 变更"
	if len(summaryParts) > 0 {
		summary = "目录监控：" + strings.Join(summaryParts, "，")
	}
	if backoffSkipped > 0 && deps.Logger != nil {
		deps.Logger.InfoContext(ctx, summary,
			"count", totalTransferred,
			"queued", queuedFiles,
			"backoff_skipped", backoffSkipped,
			"failed", totalFailed,
		)
	}

	emitOutcome(scheduler.JobOutcome{
		Changed: totalTransferred > 0 || queuedFiles > 0,
		Summary: summary,
		Metrics: map[string]any{
			"count":           totalTransferred,
			"u115_count":      u115Res.Stats.Processed,
			"queued":          queuedFiles,
			"unstable":        unstableSkipped,
			"backoff_skipped": backoffSkipped,
			"excluded":        totalExcluded,
			"deferred":        totalDeferred,
			"failed":          totalFailed,
		},
	})
	if report != nil {
		report(100, summary, nil)
	}
	return u115Err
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
	return hasIncompleteMonitorSuffix(name)
}

func hasIncompleteMonitorSuffix(name string) bool {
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

// inspectMonitorBlurayDir 整盘检查 BDMV 原盘的写入稳定性与有效体积：
// 盘内若存在任意未完成下载临时文件（.part/.!qB/.tmp 等）或任一非垃圾文件的 ModTime 处于 stableWindow 内，
// 则整盘暂缓，防止下载未完成时提前搬运残盘；稳定后返回 CalcBlurayDirSize 与盘内最新 mtimeNano 作为整盘指纹。
func inspectMonitorBlurayDir(blurayRoot string, now time.Time, stableWindow time.Duration) (size int64, maxMtimeNano int64, stable bool, hasIncomplete bool) {
	stable = true
	var fileCount int
	_ = filepath.WalkDir(blurayRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != blurayRoot && isIgnoredMonitorDirName(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if chain.IsBlurayJunkFileName(name) {
			return nil
		}
		if hasIncompleteMonitorSuffix(name) {
			hasIncomplete = true
			stable = false
			return fs.SkipAll
		}
		if strings.HasPrefix(name, ".") {
			return nil
		}
		info, serr := os.Stat(p)
		if serr != nil || info.IsDir() {
			return nil
		}
		fileCount++
		mt := info.ModTime()
		if now.Sub(mt) < stableWindow {
			stable = false
		}
		if ns := mt.UnixNano(); ns > maxMtimeNano {
			maxMtimeNano = ns
		}
		return nil
	})
	if hasIncomplete || !stable || fileCount == 0 {
		return 0, maxMtimeNano, false, hasIncomplete
	}
	size = chain.CalcBlurayDirSize(blurayRoot)
	return size, maxMtimeNano, size > 0, false
}

// countSiblingBlurayDirsForMonitor 统计同合集父目录下的 BDMV 碟片数量。
// 当原盘直接位于 scanRoot 顶层时（多部独立单碟电影平铺在同一监控根下）恒返回 1，防止给单碟电影误加 Disc 1 目录。
func countSiblingBlurayDirsForMonitor(blurayRoot, scanRoot string) int {
	cleanBD := filepath.Clean(blurayRoot)
	cleanRoot := filepath.Clean(scanRoot)
	parentDir := filepath.Dir(cleanBD)
	if parentDir == "" || parentDir == "." || parentDir == "/" || parentDir == cleanRoot {
		return 1
	}
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		return 1
	}
	count := 0
	for _, ent := range entries {
		if !ent.IsDir() || isIgnoredMonitorDirName(ent.Name()) {
			continue
		}
		if chain.IsLocalBlurayDir(filepath.Join(parentDir, ent.Name())) {
			count++
		}
	}
	if count < 1 {
		return 1
	}
	return count
}

func loadDirectoryMonitorState(ctx context.Context, database *db.DB) (map[string]directoryMonitorFileFingerprint, error) {
	out := make(map[string]directoryMonitorFileFingerprint)
	if database == nil {
		return out, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	raw, ok, err := database.GetConfigRaw(ctx, directoryMonitorStateConfigKey)
	if err != nil {
		return nil, err
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return out, nil
	}
	directoryMonitorJSONDecodeCount.Add(1)
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return make(map[string]directoryMonitorFileFingerprint), nil
	}
	return out, nil
}

func saveDirectoryMonitorState(ctx context.Context, database *db.DB, state map[string]directoryMonitorFileFingerprint) error {
	if database == nil {
		return nil
	}
	return database.SetConfig(ctx, directoryMonitorStateConfigKey, state)
}

func collectMissingDirectoryMonitorEntries(
	state map[string]directoryMonitorFileFingerprint,
	existingRoots []string,
	seenExistingKeys map[string]struct{},
	statFn func(string) (os.FileInfo, error),
) map[string]directoryMonitorFileFingerprint {
	if len(state) == 0 || len(existingRoots) == 0 {
		return nil
	}
	if statFn == nil {
		statFn = os.Stat
	}
	var missing map[string]directoryMonitorFileFingerprint
	for k, fp := range state {
		if _, alive := seenExistingKeys[k]; alive {
			continue
		}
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
		if _, err := statFn(cleanPath); errors.Is(err, os.ErrNotExist) {
			if missing == nil {
				missing = make(map[string]directoryMonitorFileFingerprint)
			}
			missing[k] = fp
		}
	}
	return missing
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
