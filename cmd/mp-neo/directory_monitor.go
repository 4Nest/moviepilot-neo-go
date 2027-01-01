package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

const (
	directoryMonitorStateConfigKey             = "DirectoryMonitorProcessedState"
	directoryMonitorDefaultStableWindow        = 30 * time.Second
	directoryMonitorDefaultSizeRecheckInterval = 250 * time.Millisecond
	directoryMonitorBackfillSkewTolerance      = 2 * time.Second
	directoryMonitorContradictionSkewTolerance = 5 * time.Second
	maxDirectoryMonitorStateEntries            = 20000
	directoryMonitorMaxLastErrorRunes          = 200
	directoryMonitorMaxSymlinkWalkDepth        = 32
	directoryMonitorUnmountMinEntries          = 2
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
	Skipped       bool   `json:"skipped,omitempty"`
	RuleSignature string `json:"rule_signature,omitempty"`
	SkippedDest   string `json:"skipped_dest,omitempty"`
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
	NowFn               func() time.Time
	StableWindow        time.Duration
	SizeRecheckInterval time.Duration
	OnOutcome           func(scheduler.JobOutcome)
	StatFn              func(string) (os.FileInfo, error)
}

type overlappingMonitorRoot struct {
	DownloadPath string
	LibraryRoot  string
}

type directoryMonitorScanPlan struct {
	ScanRoots                 []string
	ExcludedLibraryRoots      map[string]struct{}
	ExcludedLibraryRootsLower map[string]struct{}
	ExcludedLibraryInfos      []os.FileInfo
	ExcludedLibraryFoldRoots  []string
	SkippedOverlaps           []overlappingMonitorRoot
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

	// caseInsensitiveFSCache 按已存在祖先目录缓存文件系统是否大小写不敏感（避免热路径重复 stat）
	caseInsensitiveFSCache sync.Map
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

func (s *directoryMonitorStateStore) forceClear(ctx context.Context, database *db.DB) error {
	if s == nil || database == nil {
		return nil
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.memMu.Lock()
	s.state = make(map[string]directoryMonitorFileFingerprint)
	s.loaded = true
	s.gen++
	snapGen := s.gen
	s.memMu.Unlock()

	if err := saveDirectoryMonitorState(ctx, database, map[string]directoryMonitorFileFingerprint{}); err != nil {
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

func lookupDirectoryMonitorStateForPath(ctx context.Context, database *db.DB, stateKey, rawPath string) (directoryMonitorFileFingerprint, bool, error) {
	fp, ok, err := lookupDirectoryMonitorState(ctx, database, stateKey)
	if err != nil || ok {
		return fp, ok, err
	}
	if canon := canonicalMonitorPath(rawPath); canon != "" {
		canonKey := db.NormalizeTransferSrcKey(canon)
		if canonKey != "" && canonKey != stateKey {
			return lookupDirectoryMonitorState(ctx, database, canonKey)
		}
	}
	return directoryMonitorFileFingerprint{}, false, nil
}

func normalizeLocalTransferInFlightKey(raw string) string {
	clean := filepath.Clean(strings.TrimSpace(raw))
	if clean == "" || clean == "." {
		return ""
	}
	key := canonicalMonitorPath(clean)
	if key == "" {
		key = clean
	}
	if isPathOnCaseInsensitiveFS(key) {
		key = strings.ToLower(key)
	}
	return db.NormalizeTransferSrcKey(key)
}

func recordExternalTransferMonitorFingerprint(ctx context.Context, database *db.DB, srcPath string, size, mtimeNano int64, now time.Time) {
	if database == nil || strings.TrimSpace(srcPath) == "" || size <= 0 || mtimeNano <= 0 {
		return
	}
	clean := filepath.Clean(strings.TrimSpace(srcPath))
	if clean == "" || clean == "." {
		return
	}
	cleanKey := db.NormalizeTransferSrcKey(clean)
	canon := canonicalMonitorPath(clean)
	canonKey := ""
	if canon != "" && canon != clean {
		canonKey = db.NormalizeTransferSrcKey(canon)
	}
	_ = mutateDirectoryMonitorState(ctx, database, func(latest map[string]directoryMonitorFileFingerprint) bool {
		fp := directoryMonitorFileFingerprint{
			Path:          clean,
			Size:          size,
			MtimeUnixNano: mtimeNano,
			ProcessedAt:   now.Unix(),
		}
		latest[cleanKey] = fp
		if canonKey != "" && canonKey != cleanKey {
			fpCanon := fp
			fpCanon.Path = canon
			latest[canonKey] = fpCanon
		}
		return true
	})
}

func acquireDirectoryMonitorInFlight(key string) bool {
	if key == "" {
		return true
	}
	directoryMonitorInFlightMu.Lock()
	defer directoryMonitorInFlightMu.Unlock()
	if _, exists := directoryMonitorInFlight[key]; exists {
		return false
	}
	directoryMonitorInFlight[key] = struct{}{}
	return true
}

func releaseDirectoryMonitorInFlight(key string) {
	if key == "" {
		return
	}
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
	localErr := getDirectoryMonitorStateStore(f.db).forceClear(ctx, f.db)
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
	monitorRulesSig := computeLocalMonitorRulesSignature(ctx, deps.DB, localRoot)
	statFn := opts.StatFn
	if statFn == nil {
		statFn = os.Stat
	}
	pathGuard := domain.CompilePathGuard(domain.PathGuardOptions{MustExist: true})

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
		firstCandSampledAt time.Time
	)

	lookupInitialFP := func(stateKey, cleanPath string) (directoryMonitorFileFingerprint, bool) {
		if fp, ok := initialState[stateKey]; ok {
			return fp, true
		}
		if canon := canonicalMonitorPath(cleanPath); canon != "" {
			canonKey := db.NormalizeTransferSrcKey(canon)
			if canonKey != "" && canonKey != stateKey {
				if fp, ok := initialState[canonKey]; ok {
					seenExistingKeys[canonKey] = struct{}{}
					return fp, true
				}
			}
		}
		return directoryMonitorFileFingerprint{}, false
	}

	addCandidate := func(cleanPath, scanRoot string, size, mtimeNano int64, isBlurayDir, fromVideoTS bool) {
		stateKey := db.NormalizeTransferSrcKey(cleanPath)
		seenExistingKeys[stateKey] = struct{}{}
		fp, exists := lookupInitialFP(stateKey, cleanPath)
		if exists {
			skip, isBackoff := isFingerprintSkippingCandidate(fp, size, mtimeNano, nowFn().Unix(), monitorRulesSig, statFn)
			if skip {
				if isBackoff {
					if _, counted := backoffSkippedKeys[stateKey]; !counted {
						backoffSkippedKeys[stateKey] = struct{}{}
						backoffSkipped++
					}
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
		if firstCandSampledAt.IsZero() {
			firstCandSampledAt = time.Now()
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
		realRoot, rerr := filepath.EvalSymlinks(scanRoot)
		if rerr != nil {
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "目录监控根目录符号链接解析失败，跳过扫描", "dir", scanRoot, "error", rerr.Error())
			}
			continue
		}
		realRoot = filepath.Clean(realRoot)
		if _, status, msg := pathGuard.ValidateSafeLocalPath(realRoot); status != domain.PathStatusOK {
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "目录监控根目录指向敏感或非法路径，已拒绝扫描",
					"dir", scanRoot, "real_dir", realRoot, "reason", msg)
			}
			continue
		}
		if plan.isExcludedLibraryDir(scanRoot, realRoot, rootInfo) {
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "跳过与媒体库目录重叠的监控根目录，防止自循环",
					"download_path", scanRoot, "real_dir", realRoot)
			}
			continue
		}
		if chain.IsLocalBlurayDir(realRoot) {
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "监控根目录本身是蓝光 BDMV 原盘目录，已跳过扫描以防拆散入库", "dir", scanRoot)
			}
			continue
		}
		existingRoots = append(existingRoots, scanRoot)

		visitedRealDirs := make(map[string]struct{})
		var visitedDirInfos []os.FileInfo

		var walkSafe func(logicalDir, realDir string, dirInfo os.FileInfo, depth int) error
		walkSafe = func(logicalDir, realDir string, dirInfo os.FileInfo, depth int) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if depth > directoryMonitorMaxSymlinkWalkDepth {
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "目录监控超过最大目录/符号链接递归深度，跳过子树",
						"dir", logicalDir, "max_depth", directoryMonitorMaxSymlinkWalkDepth)
				}
				return nil
			}
			if isMonitorDirVisited(visitedRealDirs, visitedDirInfos, realDir, dirInfo) {
				return nil
			}
			markMonitorDirVisited(visitedRealDirs, &visitedDirInfos, realDir, dirInfo)

			entries, rerr := os.ReadDir(realDir)
			if rerr != nil {
				return nil
			}
			incompleteFullNames, incompleteStems := collectIncompleteCompanionIndex(entries)

			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				name := entry.Name()
				logicalChild := filepath.Clean(filepath.Join(logicalDir, name))
				isSymlink := entry.Type()&os.ModeSymlink != 0

				var (
					childIsDir bool
					realChild  string
					childInfo  os.FileInfo
				)
				if isSymlink {
					if isIgnoredMonitorDirName(name) {
						continue
					}
					resolved, lerr := filepath.EvalSymlinks(logicalChild)
					if lerr != nil {
						continue
					}
					realChild = filepath.Clean(resolved)
					if _, status, msg := pathGuard.ValidateSafeLocalPath(realChild); status != domain.PathStatusOK {
						if deps.Logger != nil {
							deps.Logger.WarnContext(ctx, "目录监控跳过指向敏感或根目录的符号链接",
								"path", logicalChild, "target", realChild, "reason", msg)
						}
						continue
					}
					ci, serr := os.Stat(realChild)
					if serr != nil {
						continue
					}
					childInfo = ci
					childIsDir = ci.IsDir()
				} else if entry.IsDir() {
					if isIgnoredMonitorDirName(name) {
						continue
					}
					realChild = filepath.Clean(filepath.Join(realDir, name))
					ci, serr := os.Stat(realChild)
					if serr != nil || !ci.IsDir() {
						continue
					}
					childInfo = ci
					childIsDir = true
				} else {
					realChild = filepath.Clean(filepath.Join(realDir, name))
					childIsDir = false
				}

				if childIsDir {
					if plan.isExcludedLibraryDir(logicalChild, realChild, childInfo) {
						continue
					}
					if isMonitorDirVisited(visitedRealDirs, visitedDirInfos, realChild, childInfo) {
						continue
					}
					// BDMV 蓝光原盘目录：整盘校验稳定性与屏蔽词并入队，绝不穿透 BDMV/STREAM 拆散 m2ts
					if chain.IsLocalBlurayDir(realChild) {
						if matched, rule := excludeMatcher.Match(logicalChild, scanRoot); matched {
							excludedSkipped++
							if deps.Logger != nil {
								deps.Logger.InfoContext(ctx, "目录监控命中整理屏蔽词，跳过蓝光原盘",
									"dir", filepath.Base(logicalChild), "path", logicalChild, "rule", rule)
							}
							continue
						}
						bdSize, bdMaxMtime, stable, hasIncomplete := inspectMonitorBlurayDir(realChild, nowFn(), stableWindow)
						if hasIncomplete || !stable {
							unstableSkipped++
							continue
						}
						if bdSize <= 0 {
							continue
						}
						addCandidate(logicalChild, scanRoot, bdSize, bdMaxMtime, true, false)
						continue
					}
					// DVD VIDEO_TS 原盘目录：仅收纳主正片（自动剔除 VIDEO_TS.VOB / VTS_XX_0.VOB 菜单）并跳过内部穿透
					if strings.EqualFold(name, "VIDEO_TS") {
						if dirHasIncompleteMonitorFiles(realChild) {
							unstableSkipped++
							continue
						}
						mainVOBs := chain.CollectLocalVideoFilesForMedia(realChild, domain.MediaTypeUnknown)
						for _, vobRealPath := range mainVOBs {
							cleanRealVOB := filepath.Clean(vobRealPath)
							cleanVOB := cleanRealVOB
							if relVOB, relErr := filepath.Rel(realChild, cleanRealVOB); relErr == nil && relVOB != "" && !strings.HasPrefix(relVOB, "..") {
								cleanVOB = filepath.Clean(filepath.Join(logicalChild, relVOB))
							}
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
							vInfo, verr := statFn(cleanVOB)
							if verr != nil || vInfo.IsDir() || vInfo.Size() <= 0 {
								continue
							}
							if nowFn().Sub(vInfo.ModTime()) < stableWindow {
								unstableSkipped++
								continue
							}
							addCandidate(cleanVOB, scanRoot, vInfo.Size(), vInfo.ModTime().UnixNano(), false, true)
						}
						continue
					}
					// 防御孤立/损坏的游离 BDMV 或 CERTIFICATE 目录穿透拆散
					if strings.EqualFold(name, "BDMV") || strings.EqualFold(name, "CERTIFICATE") {
						continue
					}
					if werr := walkSafe(logicalChild, realChild, childInfo, depth+1); werr != nil {
						return werr
					}
					continue
				}

				// 常规文件（含指向常规文件的符号链接）
				if isIncompleteOrHiddenMonitorFile(name) || !isSupportedLocalMonitorMediaFile(logicalChild) {
					continue
				}
				if isSymlink && plan.isExcludedLibraryPath(logicalChild, realChild) {
					continue
				}
				if hasIncompleteSiblingCompanion(name, incompleteFullNames, incompleteStems) {
					unstableSkipped++
					continue
				}
				info := childInfo
				if info == nil {
					var serr error
					info, serr = statFn(logicalChild)
					if serr != nil {
						continue
					}
				}
				if info.IsDir() || info.Size() <= 0 {
					continue
				}
				if nowFn().Sub(info.ModTime()) < stableWindow {
					unstableSkipped++
					continue
				}
				addCandidate(logicalChild, scanRoot, info.Size(), info.ModTime().UnixNano(), false, false)
			}
			return nil
		}

		walkErr := walkSafe(scanRoot, realRoot, rootInfo, 0)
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

	// 二次体积与伴生临时文件稳定性复核：
	// 防御 cp -p / rsync -t / SMB 等保留旧 mtime 的写入中文件被提前搬运截断，同时复核同目录是否出现新的 .part/.!qB 伴生文件。
	if len(candidates) > 0 {
		recheckInterval := opts.SizeRecheckInterval
		if recheckInterval == 0 {
			recheckInterval = directoryMonitorDefaultSizeRecheckInterval
		}
		if recheckInterval > 0 {
			waitDur := recheckInterval
			if !firstCandSampledAt.IsZero() {
				if elapsed := time.Since(firstCandSampledAt); elapsed < waitDur {
					waitDur -= elapsed
				} else {
					waitDur = 0
				}
			}
			if waitDur > 0 {
				timer := time.NewTimer(waitDur)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				}
			}
		}
		type dirCompanionIdx struct {
			fullNames map[string]struct{}
			stems     map[string]struct{}
		}
		dirCompCache := make(map[string]dirCompanionIdx)
		getDirComp := func(dir string) dirCompanionIdx {
			cleanDir := filepath.Clean(dir)
			if cached, ok := dirCompCache[cleanDir]; ok {
				return cached
			}
			entries, rerr := os.ReadDir(cleanDir)
			var idx dirCompanionIdx
			if rerr == nil {
				idx.fullNames, idx.stems = collectIncompleteCompanionIndex(entries)
			}
			dirCompCache[cleanDir] = idx
			return idx
		}
		stableCands := make([]candidateFile, 0, len(candidates))
		for _, cand := range candidates {
			if cand.isBlurayDir {
				realBD := canonicalMonitorPath(cand.path)
				if realBD == "" {
					realBD = cand.path
				}
				bdSize2, bdMtime2, stable2, hasInc2 := inspectMonitorBlurayDir(realBD, nowFn(), stableWindow)
				if hasInc2 || !stable2 || bdSize2 <= 0 || bdSize2 != cand.size || bdMtime2 != cand.mtime {
					unstableSkipped++
					continue
				}
				stableCands = append(stableCands, cand)
				continue
			}
			if !cand.fromVideoTS {
				compIdx := getDirComp(filepath.Dir(cand.path))
				if hasIncompleteSiblingCompanion(filepath.Base(cand.path), compIdx.fullNames, compIdx.stems) {
					unstableSkipped++
					continue
				}
			}
			info2, serr := statFn(cand.path)
			if serr != nil || info2.IsDir() || info2.Size() <= 0 ||
				info2.Size() != cand.size || info2.ModTime().UnixNano() != cand.mtime ||
				nowFn().Sub(info2.ModTime()) < stableWindow {
				unstableSkipped++
				continue
			}
			stableCands = append(stableCands, cand)
		}
		candidates = stableCands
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
	usedBatchRelPathsByScope := make(map[string]map[string]int, 2)
	usedBatchCompanionsByScope := make(map[string]map[string]bool, 2)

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
		inFlightKey := normalizeLocalTransferInFlightKey(cand.path)
		if !acquireDirectoryMonitorInFlight(inFlightKey) {
			continue
		}

		func() {
			defer releaseDirectoryMonitorInFlight(inFlightKey)

			if deps.TransferChain.HasActiveSrcPath(cand.path) {
				return
			}

			// O(1) 内存快照快速复查最新状态（零 DB 读取、零 JSON 反序列化），避免并发轮次、JobTransfer 或异步回调刚落盘指纹后重复整理
			latestFP, existsNow, lerr := lookupDirectoryMonitorStateForPath(ctx, deps.DB, cand.stateKey, cand.path)
			if lerr != nil {
				stateAbortErr = fmt.Errorf("目录监控复查文件状态失败: %w", lerr)
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "目录监控复查文件状态失败，Fail-Closed 中止本轮剩余扫描", "file", filepath.Base(cand.path), "error", lerr.Error())
				}
				return
			}
			priorFailedCount := 0
			if existsNow {
				skip, isBackoff := isFingerprintSkippingCandidate(latestFP, cand.size, cand.mtime, nowFn().Unix(), monitorRulesSig, statFn)
				if skip {
					if isBackoff {
						if _, counted := backoffSkippedKeys[cand.stateKey]; !counted {
							backoffSkippedKeys[cand.stateKey] = struct{}{}
							backoffSkipped++
						}
					}
					return
				}
				if latestFP.Size == cand.size && latestFP.MtimeUnixNano == cand.mtime {
					priorFailedCount = latestFP.FailedCount
				}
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
				parsed  *domain.ParsedMedia
				media   *domain.MediaInfo
				metaErr error
			)
			if deps.MediaChain != nil {
				parsed, media, metaErr = deps.MediaChain.Recognize(ctx, recogTitle, "", dirChain, !cand.isBlurayDir)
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

			if !media.HasValidExternalMetadata() {
				displayMedia := buildUnrecognizedDisplayMedia(parsed, baseName)
				dirRule := resolveDirectoryRuleForLocalMonitor(ctx, deps.DB, cand.path, displayMedia.Type, "", localRoot)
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
				reason := buildUnrecognizedMetadataBlockReason(metaErr)
				failedFiles++
				failedFP := recordSyncFailure(reason)
				season, hasSeason, episodes := extractSeasonEpisodesForBlockedTask(parsed, displayMedia)
				targetSlug := normalizeCloudStorageSlug(dirRule.DestStorage)
				if !isCloudStorageLabel(targetSlug) {
					targetSlug = "u115"
				}
				deps.TransferChain.RecordBlockedFailure(ctx, chain.TransferTask{
					SrcStorage:            "local",
					SrcPath:               cand.path,
					DestStorage:           dirRule.DestStorage,
					DestRoot:              dirRule.DestRoot,
					StorageSlug:           targetSlug,
					Mode:                  dirRule.Mode,
					SourceRoot:            dirRule.SourceRoot,
					Media:                 displayMedia,
					Parsed:                parsed,
					Season:                season,
					HasSeason:             hasSeason,
					Episodes:              episodes,
					EpisodeGroup:          strings.TrimSpace(parsed.EpisodeGroup),
					FileSize:              cand.size,
					TransferSource:        "organize",
					SkipBlacklist:         true,
					SuppressFailureNotify: priorFailedCount > 0,
				}, reason)
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "目录监控元数据识别失败，已阻止未识别文件入库",
						"file", baseName,
						"path", cand.path,
						"failed_count", failedFP.FailedCount,
						"next_retry_at", time.Unix(failedFP.NextRetryAt, 0).Format("2006-01-02 15:04:05"),
						"error", reason,
					)
				}
				return
			}
			if strings.TrimSpace(media.Title) == "" {
				media.Title = strings.TrimSpace(parsed.Title)
			}
			if media.Type == "" || media.Type == domain.MediaTypeUnknown {
				media.Type = parsed.Type
			}
			if media.Year == "" {
				media.Year = parsed.Year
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

			dirRule := resolveDirectoryRuleForLocalMonitor(ctx, deps.DB, cand.path, media.Type, mediaCat, localRoot)
			if strings.TrimSpace(dirRule.SourceRoot) == "" && strings.TrimSpace(cand.scanRoot) != "" {
				dirRule.SourceRoot = cand.scanRoot
			}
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
			relPath, rerr := buildMediaRelPathForPolicyWithMeta(ctx, deps.DB, deps.CategoryMatcher, deps.MediaChain, parsed, media, cand.path, dirRule, deps.RenameHooks)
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
			if cand.isBlurayDir && dirRule.Renaming {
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
			scopeKey := batchTargetScopeKey(dirRule.DestStorage, dirRule.DestRoot)
			usedBatchRelPaths := usedBatchRelPathsByScope[scopeKey]
			if usedBatchRelPaths == nil {
				usedBatchRelPaths = make(map[string]int, len(candidates))
				usedBatchRelPathsByScope[scopeKey] = usedBatchRelPaths
			}
			usedBatchCompanions := usedBatchCompanionsByScope[scopeKey]
			if usedBatchCompanions == nil {
				usedBatchCompanions = make(map[string]bool, len(candidates)*2)
				usedBatchCompanionsByScope[scopeKey] = usedBatchCompanions
			}
			relPath = ensureUniqueBatchRelPath(relPath, usedBatchRelPaths, cand.path, cand.scanRoot)
			var companions []chain.CompanionFile
			if !cand.isBlurayDir {
				companions = chain.CollectLocalCompanionFiles(cand.path, cand.scanRoot, relPath.Base(), usedBatchCompanions)
			}

			// 转移前最后一次即时体积/mtime 校验，防识别耗时窗口内文件重新开始写入
			if !cand.isBlurayDir {
				if infoPre, perr := statFn(cand.path); perr != nil || infoPre.IsDir() || infoPre.Size() != cand.size || infoPre.ModTime().UnixNano() != cand.mtime {
					unstableSkipped++
					return
				}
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
				SkipStrm:              dirRule.SkipStrm,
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
								latest[candCopy.stateKey] = buildDirectoryMonitorSettledFingerprint(
									candCopy.path, candCopy.size, candCopy.mtime, nowFn(), monitorRulesSig, asyncOut,
								)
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
				if !out.Skipped {
					transferredFiles++
				}
				newProcessedFPs[cand.stateKey] = buildDirectoryMonitorSettledFingerprint(
					cand.path, cand.size, cand.mtime, nowFn(), monitorRulesSig, out,
				)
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

func isSameOrSubPathFold(target, root string) bool {
	if target == "" || root == "" {
		return false
	}
	if strings.EqualFold(target, root) {
		return true
	}
	if root == "/" {
		return strings.HasPrefix(target, "/")
	}
	if len(target) <= len(root) {
		return false
	}
	return target[len(root)] == filepath.Separator && strings.EqualFold(target[:len(root)], root)
}

func flipASCIICaseOnce(s string) (string, bool) {
	b := []byte(s)
	flipped := false
	for i := range b {
		if b[i] >= 'a' && b[i] <= 'z' {
			b[i] -= 'a' - 'A'
			flipped = true
		} else if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
			flipped = true
		}
	}
	if !flipped {
		return s, false
	}
	return string(b), true
}

// isPathOnCaseInsensitiveFS 探测目标路径（或其最近已存在祖先目录）所在文件系统是否大小写不敏感（如 macOS APFS / SMB）。
// 结果按已存在目录缓存，避免在热路径产生重复 stat。
func isPathOnCaseInsensitiveFS(raw string) bool {
	clean := filepath.Clean(strings.TrimSpace(raw))
	if clean == "" || clean == "." {
		return false
	}
	cur := clean
	for depth := 0; depth < 64; depth++ {
		if v, ok := caseInsensitiveFSCache.Load(cur); ok {
			return v.(bool)
		}
		info, err := os.Stat(cur)
		if err == nil {
			res := probeDirCaseInsensitive(cur, info)
			caseInsensitiveFSCache.Store(cur, res)
			return res
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}

func probeDirCaseInsensitive(existingPath string, existingInfo os.FileInfo) bool {
	cur := filepath.Clean(existingPath)
	curInfo := existingInfo
	for depth := 0; depth < 32; depth++ {
		base := filepath.Base(cur)
		parent := filepath.Dir(cur)
		if base == "" || base == "." || base == "/" || parent == cur {
			break
		}
		if flippedBase, ok := flipASCIICaseOnce(base); ok && flippedBase != base {
			altPath := filepath.Join(parent, flippedBase)
			altInfo, err := os.Stat(altPath)
			if err != nil {
				return false
			}
			if curInfo == nil {
				var serr error
				curInfo, serr = os.Stat(cur)
				if serr != nil {
					return false
				}
			}
			return os.SameFile(curInfo, altInfo)
		}
		cur = parent
		curInfo = nil
	}
	return false
}

// isPhysicalSameOrSubPath 通过 os.SameFile 沿 target 向上回溯祖先目录，
// 在大小写不敏感 FS 或挂载别名场景下精确确认 target 物理上是否为 root 本身或其子目录（在大小写敏感 FS 上零误判）。
func isPhysicalSameOrSubPath(target, root string) bool {
	cleanTarget := filepath.Clean(strings.TrimSpace(target))
	cleanRoot := filepath.Clean(strings.TrimSpace(root))
	if cleanTarget == "" || cleanTarget == "." || cleanRoot == "" || cleanRoot == "." {
		return false
	}
	rootInfo, err := os.Stat(cleanRoot)
	if err != nil {
		return false
	}
	cur := cleanTarget
	for depth := 0; depth < 64; depth++ {
		if info, serr := os.Stat(cur); serr == nil {
			if os.SameFile(info, rootInfo) {
				return true
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}

// localPathMatchesDownloadRoot 判定本地源文件 cleanSrc/canonSrc 是否归属规则的 cleanDL 目录，
// 兼容符号链接别名与大小写不敏感文件系统。
func localPathMatchesDownloadRoot(cleanSrc, canonSrc, cleanDL string) bool {
	if isSameOrSubPath(cleanSrc, cleanDL) {
		return true
	}
	if canonSrc != "" && isSameOrSubPath(canonSrc, cleanDL) {
		return true
	}
	if canonDL := canonicalMonitorPath(cleanDL); canonDL != "" && canonDL != cleanDL {
		if isSameOrSubPath(cleanSrc, canonDL) || (canonSrc != "" && isSameOrSubPath(canonSrc, canonDL)) {
			return true
		}
	}
	if isSameOrSubPathFold(cleanSrc, cleanDL) || (canonSrc != "" && isSameOrSubPathFold(canonSrc, cleanDL)) {
		if isPhysicalSameOrSubPath(cleanSrc, cleanDL) || isPathOnCaseInsensitiveFS(cleanDL) || isPathOnCaseInsensitiveFS(cleanSrc) {
			return true
		}
	}
	return false
}

func batchTargetScopeKey(destStorage, destRoot string) string {
	storage := strings.ToLower(strings.TrimSpace(destStorage))
	if storage == "" {
		storage = "local"
	}
	var normRoot string
	if isCloudStorageLabel(storage) {
		normRoot = strings.ToLower(normalizeWiringCloudPath(destRoot))
	} else {
		clean := filepath.Clean(strings.TrimSpace(destRoot))
		if canon := canonicalMonitorPath(clean); canon != "" {
			clean = canon
		}
		normRoot = strings.ToLower(filepath.ToSlash(clean))
	}
	return storage + "\x00" + normRoot
}

func computeLocalMonitorRulesSignature(ctx context.Context, database *db.DB, localRoot string) string {
	if database == nil {
		return ""
	}
	defaultMode, defaultStorage, defaultOverwrite, defaultDeleteSource := resolveTransferPolicyDetailForDest(ctx, database, localRoot)
	useType, useCat := resolveDirFolderFlagsFromDB(ctx, database)

	var parts []string
	parts = append(parts, fmt.Sprintf("default|%s|%s|%s|%t|%t|%t|%s",
		defaultStorage, string(defaultMode), defaultOverwrite, defaultDeleteSource, useType, useCat, filepath.Clean(strings.TrimSpace(localRoot))))

	if raw, ok, err := database.GetConfig(ctx, "Directories"); err == nil && ok && raw != nil {
		if arr, ok := raw.([]any); ok {
			var ruleParts []string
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
				srcStorage := strings.ToLower(strings.TrimSpace(firstMapString(m, "storage", "download_storage")))
				if srcStorage != "" && srcStorage != "local" {
					continue
				}
				mt := strings.ToLower(strings.TrimSpace(firstMapString(m, "monitor_type")))
				if !domain.IsDirectoryMonitorScanEnabled(mt) {
					continue
				}
				pol := parseDirectoryEntryPolicyWithDefault(m, localRoot, resolveEnvDefaultTransferType(ctx, database))
				ruleParts = append(ruleParts, fmt.Sprintf("rule|%d|%s|%s|%s|%s|%s|%s|%t|%t|%t|%t|%t|%s|%s",
					toIntDirectoryPriority(m["priority"]),
					mt,
					filepath.Clean(strings.TrimSpace(firstMapString(m, "download_path", "dir_src_path"))),
					pol.DestStorage,
					pol.DestRoot,
					string(pol.Mode),
					pol.OverwriteMode,
					pol.DeleteSource,
					pol.Renaming,
					pol.Scraping,
					pol.UseTypeFolder,
					pol.UseCatFolder,
					strings.TrimSpace(firstMapString(m, "media_type")),
					strings.TrimSpace(firstMapString(m, "media_category")),
				))
			}
			sort.Strings(ruleParts)
			parts = append(parts, ruleParts...)
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:8])
}

func buildDirectoryMonitorSettledFingerprint(
	candPath string,
	size, mtimeNano int64,
	now time.Time,
	monitorRulesSig string,
	out *chain.TransferOutcome,
) directoryMonitorFileFingerprint {
	fp := directoryMonitorFileFingerprint{
		Path:          candPath,
		Size:          size,
		MtimeUnixNano: mtimeNano,
		ProcessedAt:   now.Unix(),
	}
	if out != nil && out.Skipped {
		fp.Skipped = true
		fp.RuleSignature = monitorRulesSig
		destStor := strings.ToLower(strings.TrimSpace(out.DestStorage))
		if (destStor == "" || destStor == "local") && strings.TrimSpace(out.DestPath) != "" {
			fp.SkippedDest = filepath.Clean(strings.TrimSpace(out.DestPath))
		}
	}
	return fp
}

func isFingerprintSkippingCandidate(
	fp directoryMonitorFileFingerprint,
	size, mtimeNano, nowUnix int64,
	monitorRulesSig string,
	statFn func(string) (os.FileInfo, error),
) (skip bool, isBackoff bool) {
	if fp.Size != size || fp.MtimeUnixNano != mtimeNano {
		return false, false
	}
	if fp.isFailureBackoff() {
		if fp.NextRetryAt > nowUnix {
			return true, true
		}
		return false, false
	}
	if !fp.Skipped {
		return true, false
	}
	// Skipped 指纹仅在规则签名未变化且既有目标文件仍存在时跳过；
	// 一旦用户修改 overwrite_mode、切换 library_path 或删除既有目标文件，立即放行重整。
	if fp.RuleSignature == "" || monitorRulesSig == "" || fp.RuleSignature != monitorRulesSig {
		return false, false
	}
	if fp.SkippedDest != "" {
		if statFn == nil {
			statFn = os.Stat
		}
		if _, err := statFn(fp.SkippedDest); errors.Is(err, os.ErrNotExist) {
			return false, false
		}
	}
	return true, false
}

func isMonitorDirVisited(visited map[string]struct{}, visitedInfos []os.FileInfo, realDir string, info os.FileInfo) bool {
	if _, ok := visited[realDir]; ok {
		return true
	}
	if info != nil {
		for _, seen := range visitedInfos {
			if os.SameFile(info, seen) {
				return true
			}
		}
	}
	return false
}

func markMonitorDirVisited(visited map[string]struct{}, visitedInfos *[]os.FileInfo, realDir string, info os.FileInfo) {
	visited[realDir] = struct{}{}
	if info != nil {
		*visitedInfos = append(*visitedInfos, info)
	}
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

func (p *directoryMonitorScanPlan) addExcludedLibraryRoot(raw string) {
	if p == nil {
		return
	}
	if p.ExcludedLibraryRoots == nil {
		p.ExcludedLibraryRoots = make(map[string]struct{})
	}
	if p.ExcludedLibraryRootsLower == nil {
		p.ExcludedLibraryRootsLower = make(map[string]struct{})
	}
	cleanRoot := filepath.Clean(strings.TrimSpace(raw))
	if cleanRoot == "" || cleanRoot == "." {
		return
	}
	addExcludedLibraryRoot(p.ExcludedLibraryRoots, cleanRoot)
	p.ExcludedLibraryRootsLower[strings.ToLower(cleanRoot)] = struct{}{}

	canon := canonicalMonitorPath(cleanRoot)
	if canon != "" {
		p.ExcludedLibraryRootsLower[strings.ToLower(canon)] = struct{}{}
	}

	if info, err := os.Stat(cleanRoot); err == nil {
		dupInfo := false
		for _, existing := range p.ExcludedLibraryInfos {
			if os.SameFile(info, existing) {
				dupInfo = true
				break
			}
		}
		if !dupInfo {
			p.ExcludedLibraryInfos = append(p.ExcludedLibraryInfos, info)
		}
	} else if isPathOnCaseInsensitiveFS(cleanRoot) {
		p.ExcludedLibraryFoldRoots = append(p.ExcludedLibraryFoldRoots, cleanRoot)
		if canon != "" && !strings.EqualFold(canon, cleanRoot) {
			p.ExcludedLibraryFoldRoots = append(p.ExcludedLibraryFoldRoots, canon)
		}
	}
}

func (p *directoryMonitorScanPlan) isExcludedLibraryDir(cleanPath, realPath string, info os.FileInfo) bool {
	if p == nil {
		return false
	}
	if _, isLib := p.ExcludedLibraryRoots[cleanPath]; isLib {
		return true
	}
	if realPath != "" {
		if _, isLib := p.ExcludedLibraryRoots[realPath]; isLib {
			return true
		}
	}
	if info != nil && len(p.ExcludedLibraryInfos) > 0 {
		for _, libInfo := range p.ExcludedLibraryInfos {
			if os.SameFile(info, libInfo) {
				return true
			}
		}
	}
	for _, foldRoot := range p.ExcludedLibraryFoldRoots {
		if isSameOrSubPathFold(cleanPath, foldRoot) || (realPath != "" && isSameOrSubPathFold(realPath, foldRoot)) {
			return true
		}
	}
	return false
}

func (p *directoryMonitorScanPlan) isExcludedLibraryPath(cleanPath, realPath string) bool {
	if p == nil {
		return false
	}
	for libRoot := range p.ExcludedLibraryRoots {
		if isSameOrSubPath(cleanPath, libRoot) || (realPath != "" && isSameOrSubPath(realPath, libRoot)) {
			return true
		}
		if (isSameOrSubPathFold(cleanPath, libRoot) || (realPath != "" && isSameOrSubPathFold(realPath, libRoot))) &&
			(isPhysicalSameOrSubPath(cleanPath, libRoot) || (realPath != "" && isPhysicalSameOrSubPath(realPath, libRoot)) || isPathOnCaseInsensitiveFS(libRoot)) {
			return true
		}
	}
	return false
}

func collectDirectoryMonitorScanPlan(ctx context.Context, database *db.DB, localRoot string) directoryMonitorScanPlan {
	plan := directoryMonitorScanPlan{
		ExcludedLibraryRoots:      make(map[string]struct{}),
		ExcludedLibraryRootsLower: make(map[string]struct{}),
	}
	if localRoot != "" {
		plan.addExcludedLibraryRoot(localRoot)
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
	var seenScanInfos []os.FileInfo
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
				plan.addExcludedLibraryRoot(libRaw)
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
		if info, serr := os.Stat(cleanDL); serr == nil && info.IsDir() {
			physDup := false
			for _, prev := range seenScanInfos {
				if os.SameFile(info, prev) {
					physDup = true
					break
				}
			}
			if physDup {
				continue
			}
			seenScanInfos = append(seenScanInfos, info)
		}
		seenScan[cleanDL] = struct{}{}
		rawScanRoots = append(rawScanRoots, cleanDL)
	}

	// 过滤掉与任一 ExcludedLibraryRoots 重叠（相等或位于其子树内，含 symlink 规范路径与大小写不敏感 FS 物理同源比对）的 scanRoot，阻断自循环
	for _, scanRoot := range rawScanRoots {
		canonScan := canonicalMonitorPath(scanRoot)
		overlappedLib := ""
		for libRoot := range plan.ExcludedLibraryRoots {
			if isSameOrSubPath(scanRoot, libRoot) || isSameOrSubPath(canonScan, libRoot) {
				overlappedLib = libRoot
				break
			}
			if isPhysicalSameOrSubPath(scanRoot, libRoot) || (canonScan != "" && canonScan != scanRoot && isPhysicalSameOrSubPath(canonScan, libRoot)) {
				overlappedLib = libRoot
				break
			}
			if (isSameOrSubPathFold(scanRoot, libRoot) || isSameOrSubPathFold(canonScan, libRoot)) &&
				(isPathOnCaseInsensitiveFS(scanRoot) || isPathOnCaseInsensitiveFS(libRoot)) {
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

var incompleteMonitorFileSuffixes = [...]string{
	".part",
	".!qb",
	".tmp",
	".crdownload",
	".downloading",
	".aria2",
	".temp",
	".bc!",
	".utpart",
}

func hasIncompleteMonitorSuffix(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, suffix := range incompleteMonitorFileSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// stripIncompleteMonitorSuffixes 剥离文件名尾部的未完成下载后缀（支持大小写与多层后缀如 .mkv.part.tmp）。
func stripIncompleteMonitorSuffixes(name string) (base string, stripped bool) {
	cur := strings.ToLower(strings.TrimSpace(name))
	for {
		matched := false
		for _, suffix := range incompleteMonitorFileSuffixes {
			if strings.HasSuffix(cur, suffix) && len(cur) > len(suffix) {
				cur = cur[:len(cur)-len(suffix)]
				matched = true
				stripped = true
				break
			}
		}
		if !matched {
			break
		}
	}
	return cur, stripped
}

// collectIncompleteCompanionIndex 从同目录条目中索引所有未完成临时伴生文件对应的目标文件名与 stem（小写），
// 用于精准拦截同目录存在 .part/.!qB/.aria2/.tmp 或 rsync 隐藏临时文件（.foo.mkv.xxxxxx）的主视频，绝不误伤同目录无关视频。
func collectIncompleteCompanionIndex(entries []fs.DirEntry) (fullNames map[string]struct{}, stems map[string]struct{}) {
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(strings.TrimSpace(name))
		if lower == "" {
			continue
		}
		if strippedBase, ok := stripIncompleteMonitorSuffixes(lower); ok && strippedBase != "" {
			if fullNames == nil {
				fullNames = make(map[string]struct{})
			}
			if stems == nil {
				stems = make(map[string]struct{})
			}
			// 去掉可能存在的前导点（如 .foo.mkv.part）
			cleanBase := strings.TrimPrefix(strippedBase, ".")
			if cleanBase != "" {
				fullNames[cleanBase] = struct{}{}
				if ext := filepath.Ext(cleanBase); ext != "" && isSupportedLocalMonitorMediaFile(cleanBase) {
					stems[strings.TrimSuffix(cleanBase, ext)] = struct{}{}
				} else {
					stems[cleanBase] = struct{}{}
				}
			}
			continue
		}
		// 兼容 rsync 写入期间生成的同目录隐藏临时文件：.<orig_filename>.<random6>
		if strings.HasPrefix(lower, ".") && len(lower) > 2 {
			rest := lower[1:]
			if lastDot := strings.LastIndexByte(rest, '.'); lastDot > 0 {
				candidate := rest[:lastDot]
				if isSupportedLocalMonitorMediaFile(candidate) {
					if fullNames == nil {
						fullNames = make(map[string]struct{})
					}
					if stems == nil {
						stems = make(map[string]struct{})
					}
					fullNames[candidate] = struct{}{}
					if ext := filepath.Ext(candidate); ext != "" {
						stems[strings.TrimSuffix(candidate, ext)] = struct{}{}
					}
				}
			}
		}
	}
	return fullNames, stems
}

func hasIncompleteSiblingCompanion(fileName string, fullNames, stems map[string]struct{}) bool {
	if len(fullNames) == 0 && len(stems) == 0 {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(fileName))
	if lower == "" {
		return false
	}
	if _, hit := fullNames[lower]; hit {
		return true
	}
	if ext := filepath.Ext(lower); ext != "" {
		stem := strings.TrimSuffix(lower, ext)
		if _, hit := stems[stem]; hit {
			return true
		}
	}
	return false
}

func dirHasIncompleteMonitorFiles(dirPath string) bool {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if hasIncompleteMonitorSuffix(entry.Name()) {
			return true
		}
	}
	return false
}

// inspectMonitorBlurayDir 整盘检查 BDMV 原盘的写入稳定性与有效体积：
// 盘内若存在任意未完成下载临时文件（.part/.!qB/.tmp 等）或任一非垃圾文件的 ModTime 处于 stableWindow 内，
// 则整盘暂缓，防止下载未完成时提前搬运残盘；安全跟随合法符号链接并防环，稳定后返回 CalcBlurayDirSize 与盘内最新 mtimeNano 作为整盘指纹。
func inspectMonitorBlurayDir(blurayRoot string, now time.Time, stableWindow time.Duration) (size int64, maxMtimeNano int64, stable bool, hasIncomplete bool) {
	realRoot, rerr := filepath.EvalSymlinks(blurayRoot)
	if rerr != nil {
		return 0, 0, false, false
	}
	realRoot = filepath.Clean(realRoot)
	rootInfo, serr := os.Stat(realRoot)
	if serr != nil || !rootInfo.IsDir() {
		return 0, 0, false, false
	}
	pathGuard := domain.CompilePathGuard(domain.PathGuardOptions{MustExist: true})
	if _, status, _ := pathGuard.ValidateSafeLocalPath(realRoot); status != domain.PathStatusOK {
		return 0, 0, false, false
	}

	stable = true
	var fileCount int
	visitedDirs := make(map[string]struct{})
	var visitedInfos []os.FileInfo

	var walkBD func(curReal string, curInfo os.FileInfo, depth int)
	walkBD = func(curReal string, curInfo os.FileInfo, depth int) {
		if hasIncomplete || depth > directoryMonitorMaxSymlinkWalkDepth {
			return
		}
		if isMonitorDirVisited(visitedDirs, visitedInfos, curReal, curInfo) {
			return
		}
		markMonitorDirVisited(visitedDirs, &visitedInfos, curReal, curInfo)

		entries, err := os.ReadDir(curReal)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if hasIncomplete {
				return
			}
			name := entry.Name()
			if chain.IsBlurayJunkFileName(name) {
				continue
			}
			childPath := filepath.Join(curReal, name)
			isSym := entry.Type()&os.ModeSymlink != 0
			if isSym {
				resolved, lerr := filepath.EvalSymlinks(childPath)
				if lerr != nil {
					continue
				}
				resolved = filepath.Clean(resolved)
				if _, status, _ := pathGuard.ValidateSafeLocalPath(resolved); status != domain.PathStatusOK {
					continue
				}
				ci, ciErr := os.Stat(resolved)
				if ciErr != nil {
					continue
				}
				if ci.IsDir() {
					if isIgnoredMonitorDirName(name) {
						continue
					}
					walkBD(resolved, ci, depth+1)
					continue
				}
				if hasIncompleteMonitorSuffix(name) {
					hasIncomplete = true
					stable = false
					return
				}
				if strings.HasPrefix(name, ".") {
					continue
				}
				fileCount++
				mt := ci.ModTime()
				if now.Sub(mt) < stableWindow {
					stable = false
				}
				if ns := mt.UnixNano(); ns > maxMtimeNano {
					maxMtimeNano = ns
				}
				continue
			}
			if entry.IsDir() {
				if isIgnoredMonitorDirName(name) {
					continue
				}
				if ci, ciErr := os.Stat(childPath); ciErr == nil && ci.IsDir() {
					walkBD(childPath, ci, depth+1)
				}
				continue
			}
			if hasIncompleteMonitorSuffix(name) {
				hasIncomplete = true
				stable = false
				return
			}
			if strings.HasPrefix(name, ".") {
				continue
			}
			info, ierr := os.Stat(childPath)
			if ierr != nil || info.IsDir() {
				continue
			}
			fileCount++
			mt := info.ModTime()
			if now.Sub(mt) < stableWindow {
				stable = false
			}
			if ns := mt.UnixNano(); ns > maxMtimeNano {
				maxMtimeNano = ns
			}
		}
	}
	walkBD(realRoot, rootInfo, 0)
	if hasIncomplete || !stable || fileCount == 0 {
		return 0, maxMtimeNano, false, hasIncomplete
	}
	size = chain.CalcBlurayDirSize(realRoot)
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
		if isIgnoredMonitorDirName(ent.Name()) {
			continue
		}
		childPath := filepath.Join(parentDir, ent.Name())
		if !ent.IsDir() {
			if ent.Type()&os.ModeSymlink == 0 {
				continue
			}
			ci, serr := os.Stat(childPath)
			if serr != nil || !ci.IsDir() {
				continue
			}
		}
		if chain.IsLocalBlurayDir(childPath) {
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
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("解析目录监控状态 JSON 失败: %w", err)
	}
	if out == nil {
		return nil, errors.New("目录监控状态 JSON 内容异常(null)")
	}
	return out, nil
}

func saveDirectoryMonitorState(ctx context.Context, database *db.DB, state map[string]directoryMonitorFileFingerprint) error {
	if database == nil {
		return nil
	}
	return database.SetConfig(ctx, directoryMonitorStateConfigKey, state)
}

func isMonitorDirEmptyOrUnreadable(dirPath string) bool {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return true
	}
	return len(entries) == 0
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

	cleanRoots := make([]string, 0, len(existingRoots))
	for _, r := range existingRoots {
		cr := filepath.Clean(strings.TrimSpace(r))
		if cr != "" && cr != "." {
			cleanRoots = append(cleanRoots, cr)
		}
	}
	if len(cleanRoots) == 0 {
		return nil
	}

	matchRoot := func(cleanPath string) string {
		best := ""
		for _, root := range cleanRoots {
			if isSameOrSubPath(cleanPath, root) || (isSameOrSubPathFold(cleanPath, root) && isPathOnCaseInsensitiveFS(root)) {
				if len(root) > len(best) {
					best = root
				}
			}
		}
		return best
	}

	// 统计各目录子树下的历史指纹总数与本轮存活数，用于识别根挂载点或子挂载点掉盘（空目录/消失 + 全部历史蒸发）
	totalByDir := make(map[string]int)
	aliveByDir := make(map[string]int)
	type candidateEntry struct {
		key       string
		fp        directoryMonitorFileFingerprint
		cleanPath string
		root      string
	}
	var toCheck []candidateEntry

	for k, fp := range state {
		checkPath := strings.TrimSpace(fp.Path)
		if checkPath == "" {
			checkPath = k
		}
		cleanPath := filepath.Clean(checkPath)
		root := matchRoot(cleanPath)
		if root == "" {
			continue
		}
		_, alive := seenExistingKeys[k]
		cur := filepath.Dir(cleanPath)
		for depth := 0; depth < 64; depth++ {
			totalByDir[cur]++
			if alive {
				aliveByDir[cur]++
			}
			if cur == root || strings.EqualFold(cur, root) {
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
		if !alive {
			toCheck = append(toCheck, candidateEntry{
				key:       k,
				fp:        fp,
				cleanPath: cleanPath,
				root:      root,
			})
		}
	}

	if len(toCheck) == 0 {
		return nil
	}

	// 阶段 1：完全无锁执行 statFn 收集确认为 ENOENT 的条目
	var enoentEntries []candidateEntry
	for _, item := range toCheck {
		if _, err := statFn(item.cleanPath); errors.Is(err, os.ErrNotExist) {
			enoentEntries = append(enoentEntries, item)
		}
	}
	if len(enoentEntries) == 0 {
		return nil
	}

	// 阶段 2：掉盘护栏（对监控根或任意中间子目录缓存空盘/断挂检测结果，防批量 ENOENT 抹除历史指纹）
	dirProtectedCache := make(map[string]bool)
	isProtectedSubtree := func(dir string, isRoot bool) bool {
		if cached, ok := dirProtectedCache[dir]; ok {
			return cached
		}
		if totalByDir[dir] < directoryMonitorUnmountMinEntries || aliveByDir[dir] > 0 {
			dirProtectedCache[dir] = false
			return false
		}
		protected := false
		if isRoot {
			protected = isMonitorDirEmptyOrUnreadable(dir)
		} else {
			if _, serr := statFn(dir); errors.Is(serr, os.ErrNotExist) {
				protected = true
			} else if isMonitorDirEmptyOrUnreadable(dir) {
				protected = true
			}
		}
		dirProtectedCache[dir] = protected
		return protected
	}

	var missing map[string]directoryMonitorFileFingerprint
	for _, item := range enoentEntries {
		if isProtectedSubtree(item.root, true) {
			continue
		}
		blockedByUnmount := false
		cur := filepath.Dir(item.cleanPath)
		for depth := 0; depth < 64; depth++ {
			if cur == item.root || strings.EqualFold(cur, item.root) {
				break
			}
			if isProtectedSubtree(cur, false) {
				blockedByUnmount = true
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
		if blockedByUnmount {
			continue
		}
		if missing == nil {
			missing = make(map[string]directoryMonitorFileFingerprint)
		}
		missing[item.key] = item.fp
	}
	return missing
}

func pruneDirectoryMonitorState(state map[string]directoryMonitorFileFingerprint, existingRoots []string) bool {
	missing := collectMissingDirectoryMonitorEntries(state, existingRoots, nil, nil)
	if len(missing) == 0 {
		return false
	}
	for k := range missing {
		delete(state, k)
	}
	return true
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

func buildUnrecognizedMetadataBlockReason(metaErr error) string {
	const base = "元数据识别失败或超时，已阻止未识别文件名入库"
	if metaErr == nil || errors.Is(metaErr, metadata.ErrNoMetadataResult) {
		return base
	}
	msg := strings.TrimSpace(metaErr.Error())
	if msg == "" {
		return base
	}
	return fmt.Sprintf("%s（%s）", base, msg)
}

// buildUnrecognizedDisplayMedia 构造仅用于整理失败历史展示的媒体信息，严禁填入任何未经外部验证的 ID。
func buildUnrecognizedDisplayMedia(parsed *domain.ParsedMedia, fallbackName string) *domain.MediaInfo {
	title := ""
	year := ""
	mType := domain.MediaTypeUnknown
	if parsed != nil {
		title = strings.TrimSpace(parsed.Title)
		year = strings.TrimSpace(parsed.Year)
		mType = parsed.Type
		if mType == "" || mType == domain.MediaTypeUnknown {
			if parsed.BeginSeason != nil || parsed.BeginEpisode != nil || len(parsed.EpisodeList) > 0 {
				mType = domain.MediaTypeTV
			} else {
				mType = domain.MediaTypeMovie
			}
		}
	}
	if title == "" {
		base := strings.TrimSpace(fallbackName)
		title = strings.TrimSuffix(base, filepath.Ext(base))
	}
	if mType == "" || mType == domain.MediaTypeUnknown {
		mType = domain.MediaTypeMovie
	}
	return &domain.MediaInfo{
		Title: title,
		Year:  year,
		Type:  mType,
	}
}

func extractSeasonEpisodesForBlockedTask(parsed *domain.ParsedMedia, media *domain.MediaInfo) (int, bool, []int) {
	if parsed == nil {
		return 0, false, nil
	}
	season := 0
	hasSeason := false
	if parsed.BeginSeason != nil {
		season = *parsed.BeginSeason
		hasSeason = true
	}
	episodes := extractEpisodesFromParsed(parsed)
	if media != nil && media.Type == domain.MediaTypeMovie && len(episodes) == 0 {
		episodes = []int{0}
	}
	return season, hasSeason, episodes
}
