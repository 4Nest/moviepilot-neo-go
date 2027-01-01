package main

import (
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

const (
	u115DirectoryMonitorStateConfigKey = "U115DirectoryMonitorProcessedState"
	u115MonitorDefaultStableWindow     = 15 * time.Second
	u115MonitorDefaultMaxBatchWait     = 60 * time.Second
	u115MonitorDefaultSelfOpTTL        = 15 * time.Minute
	u115MonitorMaxPendingItems         = 4000
	u115MonitorMaxExpandDirs           = 128
	u115MonitorMaxExpandDepth          = 12
	u115MonitorMaxExpandFiles      = 2000
	u115MonitorMaxStateFiles       = 5000 // 单文件主记录容量上限（等价于旧实现 20,000 个 4 键条目）
	u115MonitorBackfillBatch       = 200
	u115MonitorMaxTransientRetries = 3
)

func u115MonitorTransientRetryBackoff(retryCount int) time.Duration {
	switch {
	case retryCount <= 1:
		return 1 * time.Minute
	case retryCount == 2:
		return 5 * time.Minute
	default:
		return 15 * time.Minute
	}
}

var errU115MonitorDeferred = errors.New("115 目录监控处于风控冷却期，已暂缓等待恢复")

// u115MonitorScanPlan 描述 115 云盘目录监控的生效扫描计划与防自循环排除根。
type u115MonitorScanPlan struct {
	WatchRoots           []string // 归一化后的有效 115 监控来源目录（按路径长度降序，最具体路径优先）
	ExcludedLibraryRoots map[string]struct{}
	SkippedOverlaps      []overlappingMonitorRoot
}

// isSameOrSubCloudPath 判断 target 是否等于 root 或位于 root 子树内（均为规范化 POSIX 云路径）。
func isSameOrSubCloudPath(target, root string) bool {
	if target == "" || root == "" {
		return false
	}
	if root == "/" {
		return strings.HasPrefix(target, "/")
	}
	if target == root {
		return true
	}
	return strings.HasPrefix(target, root+"/")
}

// isCloudPathOverlap 判断两个云端目录路径是否重合或互为父子路径。
func isCloudPathOverlap(a, b string) bool {
	return isSameOrSubCloudPath(a, b) || isSameOrSubCloudPath(b, a)
}

func normalizeU115CloudMonitorPath(raw string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if trimmed == "" {
		return ""
	}
	clean := path.Clean("/" + strings.TrimLeft(trimmed, "/"))
	if clean == "." {
		return ""
	}
	return clean
}

// collectU115DirectoryMonitorScanPlan 收集启用的 115 云盘目录监控计划：
// 1. 收集所有 destStorage=="u115" 的 library_path 以及已启用 115 STRM 映射云端目录作为排除根；
// 2. 收集 storage=="u115" 且 monitor_type 为 monitor/all 的启用目录；
// 3. 过滤根目录 "/" 以及与任一排除根重合或互为父子路径的来源目录并记入 SkippedOverlaps；
// 4. 有效监控根按路径长度降序排列并去重，确保嵌套父子监控目录命中时最具体路径优先。
func collectU115DirectoryMonitorScanPlan(
	ctx context.Context,
	database *db.DB,
	defaultStrmRoot string,
	defaultRedirectBaseURL string,
) u115MonitorScanPlan {
	plan := u115MonitorScanPlan{
		ExcludedLibraryRoots: make(map[string]struct{}),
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

	addExcluded := func(rawPath string) {
		norm := normalizeU115CloudMonitorPath(rawPath)
		if norm == "" {
			return
		}
		plan.ExcludedLibraryRoots[norm] = struct{}{}
	}

	// 1. 纳入 STRM 媒体库映射目录（跳过内置未配置时的默认 /media 兜底项，避免干扰仅配置云端整理规则的用户）
	rtCfg := api.LoadStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL)
	for _, m := range rtCfg.EffectiveMappings {
		if !m.Enabled || m.ID == "default-media" {
			continue
		}
		slug := normalizeCloudStorageSlug(m.StorageSlug)
		if slug != "" && slug != "u115" {
			continue
		}
		addExcluded(m.CloudDir)
	}
	if tempDir := normalizeU115CloudMonitorPath(rtCfg.MultiPlaybackTempDir); tempDir != "" && tempDir != "/" {
		addExcluded(tempDir)
	}

	seenScan := make(map[string]struct{})
	var rawScanRoots []string
	for _, item := range arr {
		m, isMap := item.(map[string]any)
		if !isMap {
			continue
		}
		if en, exists := m["enabled"]; exists {
			if b, isB := en.(bool); isB && !b {
				continue
			}
		}

		// 收集全部启用规则中目标存储为 u115 的媒体库目录作为排除根
		destStorage := normalizeCloudStorageSlug(firstMapString(m, "library_storage", "dir_dest_storage"))
		if destStorage == "u115" {
			if libRaw := strings.TrimSpace(firstMapString(m, "library_path", "dir_dest_path")); libRaw != "" {
				addExcluded(libRaw)
			}
		}

		srcStorage := normalizeCloudStorageSlug(firstMapString(m, "storage", "download_storage"))
		if srcStorage != "u115" {
			continue
		}
		if !domain.IsDirectoryMonitorScanEnabled(firstMapString(m, "monitor_type")) {
			continue
		}
		dlRaw := strings.TrimSpace(firstMapString(m, "download_path", "dir_src_path"))
		if dlRaw == "" {
			continue
		}
		normDL := normalizeU115CloudMonitorPath(dlRaw)
		if normDL == "" {
			continue
		}
		if normDL == "/" {
			plan.SkippedOverlaps = append(plan.SkippedOverlaps, overlappingMonitorRoot{
				DownloadPath: "/",
				LibraryRoot:  "/",
			})
			continue
		}
		if _, dup := seenScan[normDL]; dup {
			continue
		}
		seenScan[normDL] = struct{}{}
		rawScanRoots = append(rawScanRoots, normDL)
	}

	// 按字典序排序排除根，保证 SkippedOverlaps 告警输出确定性
	excludedList := make([]string, 0, len(plan.ExcludedLibraryRoots))
	for libRoot := range plan.ExcludedLibraryRoots {
		excludedList = append(excludedList, libRoot)
	}
	sort.Strings(excludedList)

	for _, scanRoot := range rawScanRoots {
		overlappedLib := ""
		for _, libRoot := range excludedList {
			if isCloudPathOverlap(scanRoot, libRoot) {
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
		plan.WatchRoots = append(plan.WatchRoots, scanRoot)
	}

	// 嵌套父子监控目录按最具体（最长路径）优先排序
	sort.Slice(plan.WatchRoots, func(i, j int) bool {
		if len(plan.WatchRoots[i]) != len(plan.WatchRoots[j]) {
			return len(plan.WatchRoots[i]) > len(plan.WatchRoots[j])
		}
		return plan.WatchRoots[i] < plan.WatchRoots[j]
	})
	return plan
}

// matchU115MonitorRoot 检查云端路径是否落入有效 115 监控来源目录且不在任何媒体库排除根内。
// 返回最具体的监控根目录。
func matchU115MonitorRoot(cloudPath string, plan u115MonitorScanPlan) (string, bool) {
	norm := normalizeU115CloudMonitorPath(cloudPath)
	if norm == "" || norm == "/" || len(plan.WatchRoots) == 0 {
		return "", false
	}
	for libRoot := range plan.ExcludedLibraryRoots {
		if isSameOrSubCloudPath(norm, libRoot) {
			return "", false
		}
	}
	for _, root := range plan.WatchRoots {
		if isSameOrSubCloudPath(norm, root) {
			return root, true
		}
	}
	return "", false
}

// resolveU115MonitorDirectoryPolicy 专用于 115 云盘目录监控的目标规则解析：
// 1. 仅匹配 enabled != false、storage == "u115"、monitor_type 为 monitor/all 且 download_path 前缀命中的规则；
// 2. 仅允许 destStorage == "u115" 且 library_path 非空、非根、非中转目录、且不与来源监控根自循环；
// 3. 排序优先级：最长 download_path 前缀 > 媒体类型/二级分类匹配度 > priority 升序，防止误串库。
func resolveU115MonitorDirectoryPolicy(
	ctx context.Context,
	database *db.DB,
	srcCloudPath string,
	mediaType domain.MediaType,
	mediaCategory string,
	stagingPrefixes []string,
	plan u115MonitorScanPlan,
) (resolvedDirectoryPolicy, bool) {
	if database == nil {
		return resolvedDirectoryPolicy{}, false
	}
	normSrc := normalizeU115CloudMonitorPath(srcCloudPath)
	if normSrc == "" || normSrc == "/" {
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

	useType, useCat := resolveDirFolderFlagsFromDB(ctx, database)
	defaultTransferType := resolveEnvDefaultTransferType(ctx, database)

	var (
		bestEntry     map[string]any
		bestLen       = -1
		bestSpec      = -1
		bestUnmatched = 0
		bestPrio      = 0
	)
	for _, item := range arr {
		m, isMap := item.(map[string]any)
		if !isMap {
			continue
		}
		if en, exists := m["enabled"]; exists {
			if b, isB := en.(bool); isB && !b {
				continue
			}
		}
		srcStorage := normalizeCloudStorageSlug(firstMapString(m, "storage", "download_storage"))
		if srcStorage != "u115" {
			continue
		}
		if !domain.IsDirectoryMonitorScanEnabled(firstMapString(m, "monitor_type")) {
			continue
		}
		destStorage := normalizeCloudStorageSlug(firstMapString(m, "library_storage", "dir_dest_storage"))
		if destStorage != "u115" {
			continue
		}
		normDL := normalizeU115CloudMonitorPath(firstMapString(m, "download_path", "dir_src_path"))
		normLib := normalizeU115CloudMonitorPath(firstMapString(m, "library_path", "dir_dest_path"))
		if normDL == "" || normDL == "/" || normLib == "" || normLib == "/" {
			continue
		}
		if strm.IsStagingCloudPath(normLib, stagingPrefixes) {
			continue
		}
		if isCloudPathOverlap(normDL, normLib) {
			continue
		}
		overlapsWatch := false
		for _, wr := range plan.WatchRoots {
			if isCloudPathOverlap(wr, normLib) {
				overlapsWatch = true
				break
			}
		}
		if overlapsWatch {
			continue
		}
		if !isSameOrSubCloudPath(normSrc, normDL) {
			continue
		}
		mediaOK, spec, unmatched := directoryRuleMatchesMedia(m, mediaType, mediaCategory)
		if !mediaOK {
			continue
		}
		prio := toIntDirectoryPriority(m["priority"])
		if len(normDL) > bestLen ||
			(len(normDL) == bestLen && domain.IsBetterDirectoryRuleCandidate(bestEntry != nil, spec, unmatched, prio, bestSpec, bestUnmatched, bestPrio)) {
			bestEntry = m
			bestLen = len(normDL)
			bestSpec = spec
			bestUnmatched = unmatched
			bestPrio = prio
		}
	}
	if bestEntry == nil {
		return resolvedDirectoryPolicy{}, false
	}

	pol := parseDirectoryEntryPolicyWithDefault(bestEntry, "", defaultTransferType)
	pol.DestStorage = "u115"
	pol.DestRoot = normalizeU115CloudMonitorPath(pol.DestRoot)
	pol.SourceRoot = normalizeU115CloudMonitorPath(pol.SourceRoot)
	pol.Mode = chain.TransferModeCloud115Move
	if !pol.HasFolderFlags {
		pol.UseTypeFolder = useType
		pol.UseCatFolder = useCat
		pol.HasFolderFlags = true
	}
	if pol.DestRoot == "" || pol.DestRoot == "/" {
		return resolvedDirectoryPolicy{}, false
	}
	return pol, true
}

// ==================== 持久化去重状态存储（主记录 + 多别名索引 + 增量落库） ====================

type u115MonitorProcessedEntry struct {
	RemoteFileID string `json:"remote_file_id,omitempty"`
	PickCode     string `json:"pick_code,omitempty"`
	SHA1         string `json:"sha1,omitempty"`
	Path         string `json:"path,omitempty"`
	DestPath     string `json:"dest_path,omitempty"`
	Size         int64  `json:"size,omitempty"`
	ProcessedAt  int64  `json:"processed_at"`
}

type u115MonitorStateRecord struct {
	key     string
	entry   u115MonitorProcessedEntry
	seq     uint64
	heapIdx int
}

type u115MonitorStateHeap []*u115MonitorStateRecord

func (h u115MonitorStateHeap) Len() int { return len(h) }

func (h u115MonitorStateHeap) Less(i, j int) bool {
	a, b := h[i], h[j]
	if a.entry.ProcessedAt != b.entry.ProcessedAt {
		return a.entry.ProcessedAt < b.entry.ProcessedAt
	}
	if a.seq != b.seq {
		return a.seq < b.seq
	}
	return a.key < b.key
}

func (h u115MonitorStateHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}

func (h *u115MonitorStateHeap) Push(x any) {
	rec := x.(*u115MonitorStateRecord)
	rec.heapIdx = len(*h)
	*h = append(*h, rec)
}

func (h *u115MonitorStateHeap) Pop() any {
	old := *h
	n := len(old)
	rec := old[n-1]
	old[n-1] = nil
	rec.heapIdx = -1
	*h = old[:n-1]
	return rec
}

func u115MonitorStateRecordOlder(a, b *u115MonitorStateRecord) bool {
	if a.entry.ProcessedAt != b.entry.ProcessedAt {
		return a.entry.ProcessedAt < b.entry.ProcessedAt
	}
	if a.seq != b.seq {
		return a.seq < b.seq
	}
	return a.key < b.key
}

// u115MonitorStateStore 按“文件主记录 + 多别名索引”管理 115 目录监控去重状态：
//   - 内存中每文件仅存 1 份主记录（records），多别名（fid/pc/sha1|path/path）仅存短字符串引用（aliases）；
//   - 任意时刻每个别名严格归属唯一主记录，同路径新文件覆盖或更新时自动卸载旧别名，杜绝脏别名残留；
//   - 单文件整理成功后按增量单事务落库至 u115_monitor_state 表，历史补录按批单事务提交；
//   - 超限时借助最小堆 O(log N) 精准淘汰最旧主记录并在同事务删除，不再深拷贝或全量重写 systemconfig；
//   - 冷启动自动幂等迁移旧 systemconfig 大快照至独立表并删除旧键。
type u115MonitorStateStore struct {
	writeMu   sync.Mutex // 串行化冷启动加载迁移与全部写库操作，保证 DB 与内存顺序严格一致（锁序永远 writeMu -> memMu）
	memMu     sync.RWMutex
	loaded    bool
	maxFiles  int
	nextSeq   uint64
	records   map[string]*u115MonitorStateRecord
	aliases   map[string]string // aliasKey -> recordKey
	evictHeap u115MonitorStateHeap
}

var (
	u115MonitorStoresMu sync.Mutex
	u115MonitorStores   = make(map[*db.DB]*u115MonitorStateStore)
)

func newU115MonitorStateStore(maxFiles int) *u115MonitorStateStore {
	if maxFiles <= 0 {
		maxFiles = u115MonitorMaxStateFiles
	}
	return &u115MonitorStateStore{
		maxFiles: maxFiles,
		records:  make(map[string]*u115MonitorStateRecord),
		aliases:  make(map[string]string),
	}
}

func getU115MonitorStateStore(database *db.DB) *u115MonitorStateStore {
	if database == nil {
		return nil
	}
	u115MonitorStoresMu.Lock()
	defer u115MonitorStoresMu.Unlock()
	if s, ok := u115MonitorStores[database]; ok {
		return s
	}
	s := newU115MonitorStateStore(u115MonitorMaxStateFiles)
	u115MonitorStores[database] = s
	return s
}

func (s *u115MonitorStateStore) limit() int {
	if s == nil || s.maxFiles <= 0 {
		return u115MonitorMaxStateFiles
	}
	return s.maxFiles
}

func normalizeU115ProcessedEntry(e u115MonitorProcessedEntry) u115MonitorProcessedEntry {
	e.RemoteFileID = strings.TrimSpace(e.RemoteFileID)
	e.PickCode = strings.TrimSpace(e.PickCode)
	e.SHA1 = strings.ToLower(strings.TrimSpace(e.SHA1))
	e.Path = normalizeU115CloudMonitorPath(e.Path)
	e.DestPath = normalizeU115CloudMonitorPath(e.DestPath)
	return e
}

func u115MonitorRecordKey(e u115MonitorProcessedEntry) string {
	if e.RemoteFileID != "" {
		return "fid:" + e.RemoteFileID
	}
	if e.PickCode != "" {
		return "pc:" + e.PickCode
	}
	if e.SHA1 != "" && e.Path != "" {
		return "sha1:" + e.SHA1 + "|" + strings.ToLower(e.Path)
	}
	if e.Path != "" {
		return "path:" + strings.ToLower(e.Path)
	}
	return ""
}

func u115MonitorEntryToDBRow(recKey string, e u115MonitorProcessedEntry) db.U115MonitorStateRow {
	return db.U115MonitorStateRow{
		RecordKey:    recKey,
		RemoteFileID: e.RemoteFileID,
		PickCode:     e.PickCode,
		SHA1:         e.SHA1,
		CloudPath:    e.Path,
		DestPath:     e.DestPath,
		FileSize:     e.Size,
		ProcessedAt:  e.ProcessedAt,
	}
}

func u115MonitorStateKeys(fid, pickCode, sha1, cloudPath string) []string {
	var keys []string
	if id := strings.TrimSpace(fid); id != "" {
		keys = append(keys, "fid:"+id)
	}
	if pc := strings.TrimSpace(pickCode); pc != "" {
		keys = append(keys, "pc:"+pc)
	}
	normPath := normalizeU115CloudMonitorPath(cloudPath)
	if sh := strings.ToLower(strings.TrimSpace(sha1)); sh != "" && normPath != "" {
		keys = append(keys, "sha1:"+sh+"|"+strings.ToLower(normPath))
	}
	if normPath != "" {
		keys = append(keys, "path:"+strings.ToLower(normPath))
	}
	return keys
}

func (s *u115MonitorStateStore) initMapsLocked() {
	if s.records == nil {
		s.records = make(map[string]*u115MonitorStateRecord)
	}
	if s.aliases == nil {
		s.aliases = make(map[string]string)
	}
}

func (s *u115MonitorStateStore) removeRecordLocked(rec *u115MonitorStateRecord) {
	if rec == nil {
		return
	}
	for _, k := range u115MonitorStateKeys(rec.entry.RemoteFileID, rec.entry.PickCode, rec.entry.SHA1, rec.entry.Path) {
		if owner, ok := s.aliases[k]; ok && owner == rec.key {
			delete(s.aliases, k)
		}
	}
	delete(s.records, rec.key)
	if rec.heapIdx >= 0 && rec.heapIdx < len(s.evictHeap) && s.evictHeap[rec.heapIdx] == rec {
		heap.Remove(&s.evictHeap, rec.heapIdx)
	}
}

func (s *u115MonitorStateStore) insertRecordLocked(rec *u115MonitorStateRecord) {
	s.records[rec.key] = rec
	for _, k := range u115MonitorStateKeys(rec.entry.RemoteFileID, rec.entry.PickCode, rec.entry.SHA1, rec.entry.Path) {
		s.aliases[k] = rec.key
	}
	heap.Push(&s.evictHeap, rec)
}

func (s *u115MonitorStateStore) ensureLoaded(ctx context.Context, database *db.DB) error {
	if s == nil || database == nil {
		return nil
	}
	s.memMu.RLock()
	if s.loaded {
		s.memMu.RUnlock()
		return nil
	}
	s.memMu.RUnlock()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.ensureLoadedLocked(ctx, database)
}

func (s *u115MonitorStateStore) ensureLoadedLocked(ctx context.Context, database *db.DB) error {
	if s == nil || database == nil {
		return nil
	}
	s.memMu.RLock()
	if s.loaded {
		s.memMu.RUnlock()
		return nil
	}
	s.memMu.RUnlock()

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	// 1. 从独立表加载已持久化的文件主记录（按 processed_at 升序）
	dbRows, err := database.ListU115MonitorState(ctx)
	if err != nil {
		return err
	}

	maxFiles := s.limit()
	tmp := newU115MonitorStateStore(maxFiles)
	var staleDBDeletes []string

	applyInto := func(target *u115MonitorStateStore, recKey string, ent u115MonitorProcessedEntry) []string {
		keys := u115MonitorStateKeys(ent.RemoteFileID, ent.PickCode, ent.SHA1, ent.Path)
		var removedKeys []string
		seenRemoved := make(map[string]struct{}, 4)
		collectConflict := func(r *u115MonitorStateRecord) {
			if r == nil {
				return
			}
			if _, dup := seenRemoved[r.key]; dup {
				return
			}
			seenRemoved[r.key] = struct{}{}
			target.removeRecordLocked(r)
			if r.key != recKey {
				removedKeys = append(removedKeys, r.key)
			}
		}
		if prev, ok := target.records[recKey]; ok {
			collectConflict(prev)
		}
		for _, k := range keys {
			if ownerKey, ok := target.aliases[k]; ok {
				collectConflict(target.records[ownerKey])
			}
		}
		target.nextSeq++
		target.insertRecordLocked(&u115MonitorStateRecord{
			key:     recKey,
			entry:   ent,
			seq:     target.nextSeq,
			heapIdx: -1,
		})
		for len(target.records) > target.limit() && len(target.evictHeap) > 0 {
			oldest := heap.Pop(&target.evictHeap).(*u115MonitorStateRecord)
			target.removeRecordLocked(oldest)
			removedKeys = append(removedKeys, oldest.key)
		}
		return removedKeys
	}

	for _, r := range dbRows {
		ent := normalizeU115ProcessedEntry(u115MonitorProcessedEntry{
			RemoteFileID: r.RemoteFileID,
			PickCode:     r.PickCode,
			SHA1:         r.SHA1,
			Path:         r.CloudPath,
			DestPath:     r.DestPath,
			Size:         r.FileSize,
			ProcessedAt:  r.ProcessedAt,
		})
		recKey := strings.TrimSpace(r.RecordKey)
		if recKey == "" {
			recKey = u115MonitorRecordKey(ent)
		}
		if recKey == "" {
			continue
		}
		staleDBDeletes = append(staleDBDeletes, applyInto(tmp, recKey, ent)...)
	}

	// 2. 自动检测并幂等迁移旧版 systemconfig 中的 4 键重复大 JSON 快照
	rawLegacy, hasLegacy, err := database.GetConfigRaw(ctx, u115DirectoryMonitorStateConfigKey)
	if err != nil {
		return err
	}
	if hasLegacy {
		legacyEntries := parseLegacyU115MonitorStateJSON(rawLegacy)
		migratedKeys := make(map[string]struct{}, len(legacyEntries))
		for _, item := range legacyEntries {
			// 若独立表已有同键或同别名且更新（或相等）的记录，保留新表数据，防止旧快照回滚最新状态
			if existingNewerOrEqual(tmp, item.key, item.entry) {
				continue
			}
			staleDBDeletes = append(staleDBDeletes, applyInto(tmp, item.key, item.entry)...)
			migratedKeys[item.key] = struct{}{}
		}

		// 收集在最终容量窗口内存活的待迁移记录，与旧键清理在同一事务原子提交
		var upserts []db.U115MonitorStateRow
		for k := range migratedKeys {
			if rec, alive := tmp.records[k]; alive {
				upserts = append(upserts, u115MonitorEntryToDBRow(rec.key, rec.entry))
			}
		}
		// 若迁移过程中超限淘汰了原已入库的旧记录，一并在同事务清理
		var finalDeletes []string
		for _, dk := range staleDBDeletes {
			if _, alive := tmp.records[dk]; !alive {
				finalDeletes = append(finalDeletes, dk)
			}
		}
		if err := database.ApplyU115MonitorStateDelta(ctx, upserts, finalDeletes, u115DirectoryMonitorStateConfigKey); err != nil {
			return err
		}
	} else if len(staleDBDeletes) > 0 {
		var finalDeletes []string
		for _, dk := range staleDBDeletes {
			if _, alive := tmp.records[dk]; !alive {
				finalDeletes = append(finalDeletes, dk)
			}
		}
		if len(finalDeletes) > 0 {
			_ = database.DeleteU115MonitorStateKeys(ctx, finalDeletes)
		}
	}

	s.memMu.Lock()
	if !s.loaded {
		s.records = tmp.records
		s.aliases = tmp.aliases
		s.evictHeap = tmp.evictHeap
		s.nextSeq = tmp.nextSeq
		s.loaded = true
	}
	s.memMu.Unlock()
	return nil
}

type legacyMergedU115Record struct {
	key   string
	entry u115MonitorProcessedEntry
}

// parseLegacyU115MonitorStateJSON 解析旧版 systemconfig 中的 4 键重复映射并按文件主记录无损去重合并。
func parseLegacyU115MonitorStateJSON(raw string) []legacyMergedU115Record {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return nil
	}
	var legacy map[string]u115MonitorProcessedEntry
	if err := json.Unmarshal([]byte(trimmed), &legacy); err != nil || len(legacy) == 0 {
		return nil
	}

	// 按 key 排序确保合并过程完全确定性
	rawKeys := make([]string, 0, len(legacy))
	for k := range legacy {
		rawKeys = append(rawKeys, k)
	}
	sort.Strings(rawKeys)

	merged := make(map[string]u115MonitorProcessedEntry, len(legacy)/4+1)
	for _, k := range rawKeys {
		ent := legacy[k]
		if strings.TrimSpace(ent.RemoteFileID) == "" && strings.HasPrefix(k, "fid:") {
			ent.RemoteFileID = strings.TrimPrefix(k, "fid:")
		}
		if strings.TrimSpace(ent.PickCode) == "" && strings.HasPrefix(k, "pc:") {
			ent.PickCode = strings.TrimPrefix(k, "pc:")
		}
		if strings.HasPrefix(k, "sha1:") {
			rest := strings.TrimPrefix(k, "sha1:")
			if sep := strings.IndexByte(rest, '|'); sep > 0 {
				if strings.TrimSpace(ent.SHA1) == "" {
					ent.SHA1 = rest[:sep]
				}
				if strings.TrimSpace(ent.Path) == "" {
					ent.Path = rest[sep+1:]
				}
			}
		}
		if strings.TrimSpace(ent.Path) == "" && strings.HasPrefix(k, "path:") {
			ent.Path = strings.TrimPrefix(k, "path:")
		}
		ent = normalizeU115ProcessedEntry(ent)
		recKey := u115MonitorRecordKey(ent)
		if recKey == "" {
			continue
		}
		if prev, exists := merged[recKey]; exists {
			merged[recKey] = mergeLegacyU115Entry(prev, ent)
		} else {
			merged[recKey] = ent
		}
	}

	out := make([]legacyMergedU115Record, 0, len(merged))
	for k, ent := range merged {
		out = append(out, legacyMergedU115Record{key: k, entry: ent})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].entry.ProcessedAt != out[j].entry.ProcessedAt {
			return out[i].entry.ProcessedAt < out[j].entry.ProcessedAt
		}
		return out[i].key < out[j].key
	})
	return out
}

func mergeLegacyU115Entry(a, b u115MonitorProcessedEntry) u115MonitorProcessedEntry {
	newer, older := a, b
	if b.ProcessedAt >= a.ProcessedAt {
		newer, older = b, a
	}
	if newer.RemoteFileID == "" {
		newer.RemoteFileID = older.RemoteFileID
	}
	if newer.PickCode == "" {
		newer.PickCode = older.PickCode
	}
	if newer.SHA1 == "" {
		newer.SHA1 = older.SHA1
	}
	if newer.Path == "" {
		newer.Path = older.Path
	}
	if newer.DestPath == "" {
		newer.DestPath = older.DestPath
	}
	if newer.Size <= 0 {
		newer.Size = older.Size
	}
	return newer
}

func existingNewerOrEqual(store *u115MonitorStateStore, recKey string, ent u115MonitorProcessedEntry) bool {
	if prev, ok := store.records[recKey]; ok && prev.entry.ProcessedAt >= ent.ProcessedAt {
		return true
	}
	for _, k := range u115MonitorStateKeys(ent.RemoteFileID, ent.PickCode, ent.SHA1, ent.Path) {
		if ownerKey, ok := store.aliases[k]; ok {
			if prev, exists := store.records[ownerKey]; exists && prev.entry.ProcessedAt >= ent.ProcessedAt {
				return true
			}
		}
	}
	return false
}

func (s *u115MonitorStateStore) lookupByAliasLocked(aliasKey string) (*u115MonitorStateRecord, bool) {
	recKey, ok := s.aliases[aliasKey]
	if !ok {
		return nil, false
	}
	rec, exists := s.records[recKey]
	return rec, exists
}

func (s *u115MonitorStateStore) isProcessed(ctx context.Context, database *db.DB, fid, pickCode, sha1, cloudPath string, size int64) (processed bool, hadPriorState bool, err error) {
	if s == nil || database == nil {
		return false, false, nil
	}
	if err := s.ensureLoaded(ctx, database); err != nil {
		return false, false, err
	}
	normPath := normalizeU115CloudMonitorPath(cloudPath)
	cleanFID := strings.TrimSpace(fid)
	cleanPC := strings.TrimSpace(pickCode)
	cleanSHA1 := strings.ToLower(strings.TrimSpace(sha1))

	s.memMu.RLock()
	defer s.memMu.RUnlock()

	if cleanFID != "" {
		if _, ok := s.lookupByAliasLocked("fid:" + cleanFID); ok {
			return true, true, nil
		}
	}
	if cleanPC != "" {
		if _, ok := s.lookupByAliasLocked("pc:" + cleanPC); ok {
			return true, true, nil
		}
	}
	if cleanSHA1 != "" && normPath != "" {
		if rec, ok := s.lookupByAliasLocked("sha1:" + cleanSHA1 + "|" + strings.ToLower(normPath)); ok {
			ent := rec.entry
			// 同路径同 SHA1 但 RemoteFileID 或 PickCode 明确变化（如删后重新秒传转存同片），视为全新文件对象并放行
			if cleanFID != "" && ent.RemoteFileID != "" && ent.RemoteFileID != cleanFID {
				return false, true, nil
			}
			if cleanPC != "" && ent.PickCode != "" && ent.PickCode != cleanPC {
				return false, true, nil
			}
			return true, true, nil
		}
	}
	if normPath != "" {
		if rec, ok := s.lookupByAliasLocked("path:" + strings.ToLower(normPath)); ok {
			ent := rec.entry
			// 同路径存在新文件且 RemoteFileID / PickCode / SHA1 / Size 任一明确变化时，视为新转存同名文件，放行整理
			if cleanFID != "" && ent.RemoteFileID != "" && ent.RemoteFileID != cleanFID {
				return false, true, nil
			}
			if cleanPC != "" && ent.PickCode != "" && ent.PickCode != cleanPC {
				return false, true, nil
			}
			if cleanSHA1 != "" && ent.SHA1 != "" && !strings.EqualFold(ent.SHA1, cleanSHA1) {
				return false, true, nil
			}
			if size > 0 && ent.Size > 0 && ent.Size != size {
				return false, true, nil
			}
			return true, true, nil
		}
	}
	return false, false, nil
}

type u115HeapPeekItem struct {
	idx int
	rec *u115MonitorStateRecord
}

type u115HeapPeekMinHeap []u115HeapPeekItem

func (h u115HeapPeekMinHeap) Len() int { return len(h) }
func (h u115HeapPeekMinHeap) Less(i, j int) bool {
	return u115MonitorStateRecordOlder(h[i].rec, h[j].rec)
}
func (h u115HeapPeekMinHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *u115HeapPeekMinHeap) Push(x any)   { *h = append(*h, x.(u115HeapPeekItem)) }
func (h *u115HeapPeekMinHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	*h = old[:n-1]
	return it
}

// peekOldestExcludingLocked 在不修改 s.evictHeap 的前提下，以 O(k log k) 取出最多 count 条最旧且不在 excluded 中的记录。
// 单条满载且无冲突的热路径直接 O(1) 返回堆顶，零堆分配。
func (s *u115MonitorStateStore) peekOldestExcludingLocked(count int, isExcluded func(string) bool) []*u115MonitorStateRecord {
	if count <= 0 || len(s.evictHeap) == 0 {
		return nil
	}
	if count == 1 && (isExcluded == nil || !isExcluded(s.evictHeap[0].key)) {
		return []*u115MonitorStateRecord{s.evictHeap[0]}
	}
	out := make([]*u115MonitorStateRecord, 0, count)
	aux := u115HeapPeekMinHeap{{idx: 0, rec: s.evictHeap[0]}}
	n := len(s.evictHeap)
	for len(aux) > 0 && len(out) < count {
		top := heap.Pop(&aux).(u115HeapPeekItem)
		if isExcluded == nil || !isExcluded(top.rec.key) {
			out = append(out, top.rec)
		}
		left := 2*top.idx + 1
		if left < n {
			heap.Push(&aux, u115HeapPeekItem{idx: left, rec: s.evictHeap[left]})
		}
		right := left + 1
		if right < n {
			heap.Push(&aux, u115HeapPeekItem{idx: right, rec: s.evictHeap[right]})
		}
	}
	return out
}

// recordProcessed 按单文件增量持久化一条已处理记录（保留实时整理成功后的崩溃恢复能力，不重写全量快照）。
func (s *u115MonitorStateStore) recordProcessed(ctx context.Context, database *db.DB, entry u115MonitorProcessedEntry) error {
	if s == nil || database == nil {
		return nil
	}
	norm := normalizeU115ProcessedEntry(entry)
	recKey := u115MonitorRecordKey(norm)
	if recKey == "" {
		return nil
	}
	keys := u115MonitorStateKeys(norm.RemoteFileID, norm.PickCode, norm.SHA1, norm.Path)

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.ensureLoadedLocked(ctx, database); err != nil {
		return err
	}

	// 收集所有与新记录主键或任一别名冲突的旧主记录（最多 4 条，避免额外 map 分配）
	var conflictBuf [4]*u115MonitorStateRecord
	conflicts := conflictBuf[:0]
	addConflict := func(r *u115MonitorStateRecord) {
		if r == nil {
			return
		}
		for _, c := range conflicts {
			if c.key == r.key {
				return
			}
		}
		conflicts = append(conflicts, r)
	}
	if prev, ok := s.records[recKey]; ok {
		addConflict(prev)
	}
	for _, k := range keys {
		if ownerKey, ok := s.aliases[k]; ok {
			addConflict(s.records[ownerKey])
		}
	}

	newRec := &u115MonitorStateRecord{
		key:     recKey,
		entry:   norm,
		seq:     s.nextSeq + 1,
		heapIdx: -1,
	}

	maxFiles := s.limit()
	projected := len(s.records) - len(conflicts) + 1
	var evicted []*u115MonitorStateRecord
	dropNew := false

	if projected > maxFiles {
		evictNeed := projected - maxFiles
		var isConflict func(string) bool
		if len(conflicts) > 0 {
			isConflict = func(k string) bool {
				for _, c := range conflicts {
					if c.key == k {
						return true
					}
				}
				return false
			}
		}
		candidates := s.peekOldestExcludingLocked(evictNeed, isConflict)
		if evictNeed == 1 && len(candidates) == 1 {
			if u115MonitorStateRecordOlder(newRec, candidates[0]) {
				dropNew = true
			} else {
				evicted = candidates
			}
		} else {
			pool := make([]*u115MonitorStateRecord, 0, len(candidates)+1)
			pool = append(pool, candidates...)
			pool = append(pool, newRec)
			sort.Slice(pool, func(i, j int) bool {
				return u115MonitorStateRecordOlder(pool[i], pool[j])
			})
			for i := 0; i < evictNeed && i < len(pool); i++ {
				if pool[i] == newRec {
					dropNew = true
				} else {
					evicted = append(evicted, pool[i])
				}
			}
		}
	}

	var deleteKeysBuf [8]string
	deleteKeys := deleteKeysBuf[:0]
	for _, c := range conflicts {
		if dropNew || c.key != recKey {
			deleteKeys = append(deleteKeys, c.key)
		}
	}
	for _, ev := range evicted {
		deleteKeys = append(deleteKeys, ev.key)
	}

	var upsertBuf [1]db.U115MonitorStateRow
	var upserts []db.U115MonitorStateRow
	if !dropNew {
		upsertBuf[0] = u115MonitorEntryToDBRow(recKey, norm)
		upserts = upsertBuf[:]
	}

	if len(upserts) == 0 && len(deleteKeys) == 0 {
		return nil
	}
	if err := database.ApplyU115MonitorStateDelta(ctx, upserts, deleteKeys, ""); err != nil {
		return err
	}

	s.memMu.Lock()
	s.initMapsLocked()
	for _, c := range conflicts {
		s.removeRecordLocked(c)
	}
	for _, ev := range evicted {
		s.removeRecordLocked(ev)
	}
	if !dropNew {
		s.nextSeq = newRec.seq
		s.insertRecordLocked(newRec)
	}
	s.memMu.Unlock()
	return nil
}

// recordProcessedBatch 在单个数据库事务内批量提交多条已处理记录（用于历史补录等批处理路径，避免循环内逐条写库）。
func (s *u115MonitorStateStore) recordProcessedBatch(ctx context.Context, database *db.DB, entries []u115MonitorProcessedEntry) error {
	if s == nil || database == nil || len(entries) == 0 {
		return nil
	}
	if len(entries) == 1 {
		return s.recordProcessed(ctx, database, entries[0])
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.ensureLoadedLocked(ctx, database); err != nil {
		return err
	}

	stagedRecords := make(map[string]*u115MonitorStateRecord, len(entries))
	stagedAliases := make(map[string]string, len(entries)*4)
	replacedExisting := make(map[string]*u115MonitorStateRecord)

	removeStaged := func(r *u115MonitorStateRecord) {
		if r == nil {
			return
		}
		for _, k := range u115MonitorStateKeys(r.entry.RemoteFileID, r.entry.PickCode, r.entry.SHA1, r.entry.Path) {
			if owner, ok := stagedAliases[k]; ok && owner == r.key {
				delete(stagedAliases, k)
			}
		}
		delete(stagedRecords, r.key)
	}

	seqCursor := s.nextSeq
	for _, raw := range entries {
		norm := normalizeU115ProcessedEntry(raw)
		recKey := u115MonitorRecordKey(norm)
		if recKey == "" {
			continue
		}
		keys := u115MonitorStateKeys(norm.RemoteFileID, norm.PickCode, norm.SHA1, norm.Path)

		// 1. 先清理批内冲突的暂存记录
		if prevStaged, ok := stagedRecords[recKey]; ok {
			removeStaged(prevStaged)
		}
		for _, k := range keys {
			if ownerKey, ok := stagedAliases[k]; ok {
				removeStaged(stagedRecords[ownerKey])
			}
		}

		// 2. 收集与内存中既有主记录的冲突集合
		if prev, ok := s.records[recKey]; ok {
			replacedExisting[prev.key] = prev
		}
		for _, k := range keys {
			if ownerKey, ok := s.aliases[k]; ok {
				if prev, exists := s.records[ownerKey]; exists {
					replacedExisting[prev.key] = prev
				}
			}
		}

		seqCursor++
		rec := &u115MonitorStateRecord{
			key:     recKey,
			entry:   norm,
			seq:     seqCursor,
			heapIdx: -1,
		}
		stagedRecords[recKey] = rec
		for _, k := range keys {
			stagedAliases[k] = recKey
		}
	}

	if len(stagedRecords) == 0 {
		return nil
	}

	maxFiles := s.limit()
	projected := len(s.records) - len(replacedExisting) + len(stagedRecords)
	var evictedExisting []*u115MonitorStateRecord

	if projected > maxFiles {
		evictNeed := projected - maxFiles
		var isReplaced func(string) bool
		if len(replacedExisting) > 0 {
			isReplaced = func(k string) bool {
				_, ok := replacedExisting[k]
				return ok
			}
		}
		existingCands := s.peekOldestExcludingLocked(evictNeed, isReplaced)
		pool := make([]*u115MonitorStateRecord, 0, len(existingCands)+len(stagedRecords))
		pool = append(pool, existingCands...)
		for _, sr := range stagedRecords {
			pool = append(pool, sr)
		}
		sort.Slice(pool, func(i, j int) bool {
			return u115MonitorStateRecordOlder(pool[i], pool[j])
		})
		for i := 0; i < evictNeed && i < len(pool); i++ {
			victim := pool[i]
			if cur, isStaged := stagedRecords[victim.key]; isStaged && cur == victim {
				removeStaged(victim)
			} else {
				evictedExisting = append(evictedExisting, victim)
			}
		}
	}

	deleteKeys := make([]string, 0, len(replacedExisting)+len(evictedExisting))
	for k := range replacedExisting {
		if _, willUpsert := stagedRecords[k]; !willUpsert {
			deleteKeys = append(deleteKeys, k)
		}
	}
	for _, ev := range evictedExisting {
		deleteKeys = append(deleteKeys, ev.key)
	}

	upserts := make([]db.U115MonitorStateRow, 0, len(stagedRecords))
	for _, sr := range stagedRecords {
		upserts = append(upserts, u115MonitorEntryToDBRow(sr.key, sr.entry))
	}
	if len(upserts) == 0 && len(deleteKeys) == 0 {
		return nil
	}
	if err := database.ApplyU115MonitorStateDelta(ctx, upserts, deleteKeys, ""); err != nil {
		return err
	}

	s.memMu.Lock()
	s.initMapsLocked()
	for _, oldRec := range replacedExisting {
		s.removeRecordLocked(oldRec)
	}
	for _, ev := range evictedExisting {
		s.removeRecordLocked(ev)
	}
	s.nextSeq = seqCursor
	for _, sr := range stagedRecords {
		s.insertRecordLocked(sr)
	}
	s.memMu.Unlock()
	return nil
}

// forgetProcessedPaths 按源云端路径同步清理内存与持久化主记录及其全部别名（供删历史清指纹联动使用）。
func (s *u115MonitorStateStore) forgetProcessedPaths(ctx context.Context, database *db.DB, paths []string) error {
	return s.forgetProcessedEntries(ctx, database, paths, nil, nil)
}

// forgetProcessedEntries 按源云端路径、RemoteFileID 或 PickCode 同步清理内存与持久化主记录及其全部别名，
// 兼容新独立表 u115_monitor_state 与冷启动尚未迁移的旧 systemconfig JSON 快照。
func (s *u115MonitorStateStore) forgetProcessedEntries(ctx context.Context, database *db.DB, paths, fileIDs, pickCodes []string) error {
	if s == nil || database == nil || (len(paths) == 0 && len(fileIDs) == 0 && len(pickCodes) == 0) {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.ensureLoadedLocked(ctx, database); err != nil {
		return err
	}

	var toRemove []*u115MonitorStateRecord
	seen := make(map[string]struct{}, len(paths)+len(fileIDs)+len(pickCodes))
	collectAlias := func(aliasKey string) {
		if aliasKey == "" {
			return
		}
		recKey, ok := s.aliases[aliasKey]
		if !ok {
			if rec, direct := s.records[aliasKey]; direct {
				recKey = rec.key
				ok = true
			}
		}
		if !ok {
			return
		}
		if _, dup := seen[recKey]; dup {
			return
		}
		if rec, exists := s.records[recKey]; exists {
			seen[recKey] = struct{}{}
			toRemove = append(toRemove, rec)
		}
	}
	for _, rawPath := range paths {
		if norm := normalizeU115CloudMonitorPath(rawPath); norm != "" {
			collectAlias("path:" + strings.ToLower(norm))
		}
	}
	for _, rawFID := range fileIDs {
		if id := strings.TrimSpace(rawFID); id != "" {
			collectAlias("fid:" + id)
		}
	}
	for _, rawPC := range pickCodes {
		if pc := strings.TrimSpace(rawPC); pc != "" {
			collectAlias("pc:" + pc)
		}
	}
	if len(toRemove) == 0 {
		return nil
	}

	deleteKeys := make([]string, len(toRemove))
	for i, rec := range toRemove {
		deleteKeys[i] = rec.key
	}
	if err := database.DeleteU115MonitorStateKeys(ctx, deleteKeys); err != nil {
		return err
	}

	s.memMu.Lock()
	for _, rec := range toRemove {
		s.removeRecordLocked(rec)
	}
	s.memMu.Unlock()
	return nil
}

// clear 清空 115 目录监控的全部去重状态（内存 + 独立表 + 可能残留的旧 systemconfig 键）。
func (s *u115MonitorStateStore) clear(ctx context.Context, database *db.DB) error {
	if s == nil || database == nil {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := database.ClearU115MonitorState(ctx, u115DirectoryMonitorStateConfigKey); err != nil {
		return err
	}

	s.memMu.Lock()
	s.records = make(map[string]*u115MonitorStateRecord)
	s.aliases = make(map[string]string)
	s.evictHeap = nil
	s.loaded = true
	s.memMu.Unlock()
	return nil
}

func (s *u115MonitorStateStore) stats() (recordCount int, aliasCount int) {
	if s == nil {
		return 0, 0
	}
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	return len(s.records), len(s.aliases)
}

// ==================== 115 LifeEvent 目录监控协调器 ====================

type u115DirectoryMonitorOptions struct {
	NowFn            func() time.Time
	StableWindow     time.Duration
	MaxBatchWait     time.Duration
	SelfOpTTL        time.Duration
	DisableAutoTimer bool
}

type u115PendingItem struct {
	DedupKey     string
	RemoteFileID string
	PickCode     string
	SHA1         string
	CloudPath    string
	ParentCID    string
	FileSize     int64
	IsDir        bool
	MatchedRoot  string
	RetryCount   int
	FirstSeenAt  time.Time
	LastEventAt  time.Time
	ReadyAt      time.Time
}

type u115MonitorFlushStats struct {
	Processed   int
	Skipped     int
	Excluded    int
	Deferred    int
	Failed      int
	PendingLeft int
}

type u115VideoCandidate struct {
	FileID     string
	PickCode   string
	SHA1       string
	Path       string
	Name       string
	Size       int64
	ParentCID  string
	ParentDir  string
	ScanRoot   string
	RetryCount int
}

type u115SelfOpRecord struct {
	ExpiresAt    time.Time
	RemoteFileID string
}

type u115DirectoryMonitor struct {
	deps transferJobDeps
	opts u115DirectoryMonitorOptions

	mu                sync.Mutex
	closed            bool
	pending           map[string]*u115PendingItem
	pathIndex         map[string]string // lower(normCloudPath) -> DedupKey
	timer             *time.Timer
	recentSelfOps     map[string]u115SelfOpRecord
	inFlightSelfOps   map[string]int
	lastOverlapWarnAt time.Time
	lastGuardLogAt    time.Time

	flushMu  sync.Mutex
	baseCtx  context.Context
	cancelFn context.CancelFunc
	wg       sync.WaitGroup
}

func newU115DirectoryMonitor(deps transferJobDeps, opts u115DirectoryMonitorOptions) *u115DirectoryMonitor {
	if opts.StableWindow < 0 {
		opts.StableWindow = u115MonitorDefaultStableWindow
	}
	if opts.StableWindow == 0 && !opts.DisableAutoTimer {
		opts.StableWindow = u115MonitorDefaultStableWindow
	}
	if opts.MaxBatchWait <= 0 {
		opts.MaxBatchWait = u115MonitorDefaultMaxBatchWait
	}
	if opts.MaxBatchWait < opts.StableWindow {
		opts.MaxBatchWait = opts.StableWindow
	}
	if opts.SelfOpTTL <= 0 {
		opts.SelfOpTTL = u115MonitorDefaultSelfOpTTL
	}
	baseCtx, cancelFn := context.WithCancel(context.Background())
	return &u115DirectoryMonitor{
		deps:            deps,
		opts:            opts,
		pending:         make(map[string]*u115PendingItem),
		pathIndex:       make(map[string]string),
		recentSelfOps:   make(map[string]u115SelfOpRecord),
		inFlightSelfOps: make(map[string]int),
		baseCtx:         baseCtx,
		cancelFn:        cancelFn,
	}
}

func (m *u115DirectoryMonitor) now() time.Time {
	if m != nil && m.opts.NowFn != nil {
		return m.opts.NowFn()
	}
	return time.Now()
}

func (m *u115DirectoryMonitor) stableWindow() time.Duration {
	if m == nil {
		return u115MonitorDefaultStableWindow
	}
	return m.opts.StableWindow
}

// Bind 订阅 EventCloudLifeEvent，将 115 增量变更实时引入防抖去重队列。
func (m *u115DirectoryMonitor) Bind(bus *eventbus.Bus) func() {
	if m == nil || bus == nil {
		return func() {}
	}
	return bus.Subscribe(domain.EventCloudLifeEvent, func(ctx context.Context, ev domain.Event) {
		var ce cloud115.TreeChangeEvent
		switch x := ev.Payload.(type) {
		case cloud115.TreeChangeEvent:
			ce = x
		case *cloud115.TreeChangeEvent:
			if x == nil {
				return
			}
			ce = *x
		default:
			return
		}
		m.OnLifeEvent(ctx, ce)
	})
}

// Close 停止定时器并等待在途整理 flush 优雅退出。
func (m *u115DirectoryMonitor) Close(ctx context.Context) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.mu.Unlock()

	if m.cancelFn != nil {
		m.cancelFn()
	}
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// PendingCount 返回当前防抖队列中待处理条目数（供测试与可观测性检查）。
func (m *u115DirectoryMonitor) PendingCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pending)
}

func u115PendingDedupKey(fid, pickCode, sha1, normPath string) string {
	if id := strings.TrimSpace(fid); id != "" {
		return "fid:" + id
	}
	if pc := strings.TrimSpace(pickCode); pc != "" {
		return "pc:" + pc
	}
	if sh := strings.ToLower(strings.TrimSpace(sha1)); sh != "" && normPath != "" {
		return "sha1:" + sh + "|" + strings.ToLower(normPath)
	}
	return "path:" + strings.ToLower(normPath)
}

func (m *u115DirectoryMonitor) selfOpKeys(fid, pickCode, sha1, srcPath, destPath string) []string {
	keys := u115MonitorStateKeys(fid, pickCode, sha1, srcPath)
	if dp := normalizeU115CloudMonitorPath(destPath); dp != "" {
		keys = append(keys, "path:"+strings.ToLower(dp))
	}
	return keys
}

func (m *u115DirectoryMonitor) isRecentSelfOpLocked(now time.Time, fid, pickCode, sha1, cloudPath string) bool {
	// 顺带懒清理过期指纹
	if len(m.recentSelfOps) > 256 {
		for k, rec := range m.recentSelfOps {
			if now.After(rec.ExpiresAt) {
				delete(m.recentSelfOps, k)
			}
		}
	}
	cleanFID := strings.TrimSpace(fid)
	for _, k := range u115MonitorStateKeys(fid, pickCode, sha1, cloudPath) {
		if m.inFlightSelfOps[k] > 0 {
			return true
		}
		if rec, ok := m.recentSelfOps[k]; ok {
			if now.Before(rec.ExpiresAt) {
				// 对于 sha1:/path: 键，若新事件携带了全新的 RemoteFileID，说明是删后重新转存的新对象，不误判为回环
				if (strings.HasPrefix(k, "sha1:") || strings.HasPrefix(k, "path:")) &&
					cleanFID != "" && rec.RemoteFileID != "" && rec.RemoteFileID != cleanFID {
					continue
				}
				return true
			}
			delete(m.recentSelfOps, k)
		}
	}
	return false
}

func (m *u115DirectoryMonitor) beginSelfOp(fid, pickCode, sha1, srcPath, destPath string) []string {
	keys := m.selfOpKeys(fid, pickCode, sha1, srcPath, destPath)
	m.mu.Lock()
	for _, k := range keys {
		m.inFlightSelfOps[k]++
	}
	m.mu.Unlock()
	return keys
}

func (m *u115DirectoryMonitor) finishSelfOp(inFlightKeys []string, commit bool, fid, pickCode, sha1, srcPath, destPath string) {
	now := m.now()
	exp := now.Add(m.opts.SelfOpTTL)
	cleanFID := strings.TrimSpace(fid)
	m.mu.Lock()
	for _, k := range inFlightKeys {
		if m.inFlightSelfOps[k] <= 1 {
			delete(m.inFlightSelfOps, k)
		} else {
			m.inFlightSelfOps[k]--
		}
	}
	if commit {
		for _, k := range m.selfOpKeys(fid, pickCode, sha1, srcPath, destPath) {
			m.recentSelfOps[k] = u115SelfOpRecord{
				ExpiresAt:    exp,
				RemoteFileID: cleanFID,
			}
		}
	}
	m.mu.Unlock()
}

// forgetRecentSelfOps 清理指定源路径/file_id/pickcode 对应的内存自环缓存，
// 确保同进程删除整理历史后可立即重整而不必等待 SelfOpTTL 过期或重启。
func (m *u115DirectoryMonitor) forgetRecentSelfOps(paths, fileIDs, pickCodes []string) {
	if m == nil || (len(paths) == 0 && len(fileIDs) == 0 && len(pickCodes) == 0) {
		return
	}
	normLowerPaths := make(map[string]struct{}, len(paths))
	fidSet := make(map[string]struct{}, len(fileIDs))
	pcSet := make(map[string]struct{}, len(pickCodes))
	for _, p := range paths {
		if norm := normalizeU115CloudMonitorPath(p); norm != "" {
			normLowerPaths[strings.ToLower(norm)] = struct{}{}
		}
	}
	for _, id := range fileIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			fidSet[trimmed] = struct{}{}
		}
	}
	for _, pc := range pickCodes {
		if trimmed := strings.TrimSpace(pc); trimmed != "" {
			pcSet[trimmed] = struct{}{}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.recentSelfOps) == 0 {
		return
	}
	// 若按 path 匹配到了带 RemoteFileID 的条目，顺带联动清理其 fid: 键
	for k, rec := range m.recentSelfOps {
		if strings.HasPrefix(k, "path:") {
			if _, hit := normLowerPaths[strings.TrimPrefix(k, "path:")]; hit && rec.RemoteFileID != "" {
				fidSet[rec.RemoteFileID] = struct{}{}
			}
		}
	}
	for k, rec := range m.recentSelfOps {
		if strings.HasPrefix(k, "path:") {
			if _, hit := normLowerPaths[strings.TrimPrefix(k, "path:")]; hit {
				delete(m.recentSelfOps, k)
				continue
			}
		}
		if strings.HasPrefix(k, "sha1:") {
			if sep := strings.IndexByte(k, '|'); sep > 0 {
				if _, hit := normLowerPaths[k[sep+1:]]; hit {
					delete(m.recentSelfOps, k)
					continue
				}
			}
		}
		if strings.HasPrefix(k, "fid:") {
			if _, hit := fidSet[strings.TrimPrefix(k, "fid:")]; hit {
				delete(m.recentSelfOps, k)
				continue
			}
		}
		if strings.HasPrefix(k, "pc:") {
			if _, hit := pcSet[strings.TrimPrefix(k, "pc:")]; hit {
				delete(m.recentSelfOps, k)
				continue
			}
		}
		if rec.RemoteFileID != "" {
			if _, hit := fidSet[rec.RemoteFileID]; hit {
				delete(m.recentSelfOps, k)
			}
		}
	}
}

// clearRecentSelfOps 清空内存自环防抖缓存（供清空全部整理历史联动调用）。
func (m *u115DirectoryMonitor) clearRecentSelfOps() {
	if m == nil {
		return
	}
	m.mu.Lock()
	clear(m.recentSelfOps)
	m.mu.Unlock()
}

// OnLifeEvent 接收 115 增量事件：验证归属监控目录与自循环防线，合并去重并刷新稳定防抖窗口。
func (m *u115DirectoryMonitor) OnLifeEvent(ctx context.Context, ce cloud115.TreeChangeEvent) {
	if m == nil || m.deps.DB == nil {
		return
	}
	if !api.IsCloudSuiteEnabled(ctx, m.deps.DB) {
		return
	}
	slug := normalizeCloudStorageSlug(ce.StorageSlug)
	if slug != "" && slug != "u115" {
		return
	}

	normPath := normalizeU115CloudMonitorPath(ce.CloudPath)
	oldNormPath := normalizeU115CloudMonitorPath(ce.OldCloudPath)

	// 删除事件：从 pending 中移除对应条目，避免后续整理已删除资源
	if ce.Kind == cloud115.TreeChangeDelete {
		m.removePendingByEvent(ce.RemoteFileID, ce.PickCode, ce.SHA1, firstNonEmptyWiring(normPath, oldNormPath))
		return
	}

	if ce.Kind != cloud115.TreeChangeAdd && ce.Kind != cloud115.TreeChangeMove && ce.Kind != cloud115.TreeChangeRename {
		return
	}
	if normPath == "" || normPath == "/" {
		return
	}
	if !ce.IsDir {
		base := path.Base(normPath)
		if strings.HasPrefix(base, ".") || !chain.IsSupportedLocalVideoExt(path.Ext(base)) {
			return
		}
		if strings.Contains(strings.ToUpper(normPath), "/BDMV/") {
			return
		}
	} else {
		base := path.Base(normPath)
		if strings.HasPrefix(base, ".") || strings.EqualFold(base, "BDMV") || strings.EqualFold(base, "CERTIFICATE") {
			return
		}
	}

	plan := collectU115DirectoryMonitorScanPlan(ctx, m.deps.DB, m.deps.DefaultStrmRoot, m.deps.DefaultRedirectBaseURL)
	m.logOverlapsThrottled(ctx, plan.SkippedOverlaps)

	matchedRoot, matched := matchU115MonitorRoot(normPath, plan)
	if !matched {
		// 文件被移出了监控目录：顺带移除旧 pending 记录
		if oldNormPath != "" {
			m.removePendingByEvent(ce.RemoteFileID, ce.PickCode, ce.SHA1, oldNormPath)
		}
		return
	}

	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	// 自循环防回环：本系统正在整理或近期刚整理完成的文件/路径直接忽略
	if m.isRecentSelfOpLocked(now, ce.RemoteFileID, ce.PickCode, ce.SHA1, normPath) {
		return
	}

	key := u115PendingDedupKey(ce.RemoteFileID, ce.PickCode, ce.SHA1, normPath)
	lowerPath := strings.ToLower(normPath)
	lowerOldPath := strings.ToLower(oldNormPath)

	// 兼容先前仅按 path 入队、后续补齐 file_id 的事件合并
	var existing *u115PendingItem
	if it, ok := m.pending[key]; ok {
		existing = it
	} else if prevKey, ok := m.pathIndex[lowerPath]; ok {
		if it, exists := m.pending[prevKey]; exists {
			existing = it
			if prevKey != key {
				delete(m.pending, prevKey)
				it.DedupKey = key
				m.pending[key] = it
			}
		}
	} else if lowerOldPath != "" {
		if prevKey, ok := m.pathIndex[lowerOldPath]; ok {
			if it, exists := m.pending[prevKey]; exists {
				existing = it
				delete(m.pathIndex, lowerOldPath)
				if prevKey != key {
					delete(m.pending, prevKey)
					it.DedupKey = key
					m.pending[key] = it
				}
			}
		}
	}

	readyAt := now.Add(m.stableWindow())
	if existing != nil {
		if existing.CloudPath != "" {
			delete(m.pathIndex, strings.ToLower(existing.CloudPath))
		}
		if fid := strings.TrimSpace(ce.RemoteFileID); fid != "" {
			existing.RemoteFileID = fid
		}
		if pc := strings.TrimSpace(ce.PickCode); pc != "" {
			existing.PickCode = pc
		}
		if sh := strings.TrimSpace(ce.SHA1); sh != "" {
			existing.SHA1 = sh
		}
		existing.CloudPath = normPath
		if pid := strings.TrimSpace(ce.ParentCID); pid != "" {
			existing.ParentCID = pid
		}
		if ce.FileSize > 0 {
			existing.FileSize = ce.FileSize
		}
		if ce.IsDir {
			existing.IsDir = true
		}
		if len(matchedRoot) > len(existing.MatchedRoot) {
			existing.MatchedRoot = matchedRoot
		}
		existing.RetryCount = 0
		existing.LastEventAt = now
		maxReady := existing.FirstSeenAt.Add(m.opts.MaxBatchWait)
		if readyAt.After(maxReady) {
			readyAt = maxReady
		}
		existing.ReadyAt = readyAt
		m.pathIndex[lowerPath] = existing.DedupKey
	} else {
		if len(m.pending) >= u115MonitorMaxPendingItems {
			// 保护内存上限：优先淘汰最早的未到期项不太合适，保留先到先得并记告警
			if m.deps.Logger != nil {
				m.deps.Logger.WarnContext(ctx, "115 目录监控待处理队列已达上限，暂跳过新增事件", "limit", u115MonitorMaxPendingItems, "path", normPath)
			}
			return
		}
		m.pending[key] = &u115PendingItem{
			DedupKey:     key,
			RemoteFileID: strings.TrimSpace(ce.RemoteFileID),
			PickCode:     strings.TrimSpace(ce.PickCode),
			SHA1:         strings.TrimSpace(ce.SHA1),
			CloudPath:    normPath,
			ParentCID:    strings.TrimSpace(ce.ParentCID),
			FileSize:     ce.FileSize,
			IsDir:        ce.IsDir,
			MatchedRoot:  matchedRoot,
			FirstSeenAt:  now,
			LastEventAt:  now,
			ReadyAt:      readyAt,
		}
		m.pathIndex[lowerPath] = key
	}

	m.armTimerLocked(now)
}

func (m *u115DirectoryMonitor) removePendingByEvent(fid, pickCode, sha1, normPath string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pending) == 0 {
		return
	}
	var keysToRemove []string
	if id := strings.TrimSpace(fid); id != "" {
		keysToRemove = append(keysToRemove, "fid:"+id)
	}
	if pc := strings.TrimSpace(pickCode); pc != "" {
		keysToRemove = append(keysToRemove, "pc:"+pc)
	}
	if normPath != "" {
		lp := strings.ToLower(normPath)
		if k, ok := m.pathIndex[lp]; ok {
			keysToRemove = append(keysToRemove, k)
		}
		keysToRemove = append(keysToRemove, "path:"+lp)
		if sh := strings.ToLower(strings.TrimSpace(sha1)); sh != "" {
			keysToRemove = append(keysToRemove, "sha1:"+sh+"|"+lp)
		}
	}
	for _, k := range keysToRemove {
		if it, ok := m.pending[k]; ok {
			delete(m.pending, k)
			if it.CloudPath != "" {
				delete(m.pathIndex, strings.ToLower(it.CloudPath))
			}
		}
	}
}

func (m *u115DirectoryMonitor) armTimerLocked(now time.Time) {
	if m.closed || m.opts.DisableAutoTimer || len(m.pending) == 0 {
		return
	}
	var earliest time.Time
	for _, it := range m.pending {
		if earliest.IsZero() || it.ReadyAt.Before(earliest) {
			earliest = it.ReadyAt
		}
	}
	delay := earliest.Sub(now)
	if delay < 20*time.Millisecond {
		delay = 20 * time.Millisecond
	}
	if m.timer != nil {
		m.timer.Stop()
	}
	m.timer = time.AfterFunc(delay, func() {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return
		}
		m.wg.Add(1)
		m.mu.Unlock()
		defer m.wg.Done()
		if m.baseCtx.Err() != nil {
			return
		}
		_, _ = m.FlushDue(m.baseCtx)
	})
}

func (m *u115DirectoryMonitor) logOverlapsThrottled(ctx context.Context, overlaps []overlappingMonitorRoot) {
	if len(overlaps) == 0 || m.deps.Logger == nil {
		return
	}
	now := m.now()
	m.mu.Lock()
	shouldLog := m.lastOverlapWarnAt.IsZero() || now.Sub(m.lastOverlapWarnAt) >= 5*time.Minute
	if shouldLog {
		m.lastOverlapWarnAt = now
	}
	m.mu.Unlock()
	if !shouldLog {
		return
	}
	for _, ov := range overlaps {
		m.deps.Logger.WarnContext(ctx, "跳过与 115 媒体库路径重合或互为父子的云盘监控目录，严防自循环",
			"download_path", ov.DownloadPath,
			"library_root", ov.LibraryRoot,
		)
	}
}

func (m *u115DirectoryMonitor) deferItemsLocked(items []*u115PendingItem, resumeAt time.Time) {
	now := m.now()
	if resumeAt.IsZero() || !resumeAt.After(now) {
		resumeAt = now.Add(60 * time.Second)
	}
	for _, it := range items {
		if it == nil {
			continue
		}
		if cur, exists := m.pending[it.DedupKey]; exists {
			if cur.ReadyAt.Before(resumeAt) {
				cur.ReadyAt = resumeAt
			}
			continue
		}
		cp := *it
		cp.ReadyAt = resumeAt
		m.pending[cp.DedupKey] = &cp
		if cp.CloudPath != "" {
			m.pathIndex[strings.ToLower(cp.CloudPath)] = cp.DedupKey
		}
	}
	m.armTimerLocked(now)
}

// requeueRetryItemsLocked 将非风控瞬时失败项按各自退避 ReadyAt 重新放回 pending，保留 RetryCount 以防无限死循环。
func (m *u115DirectoryMonitor) requeueRetryItemsLocked(items []*u115PendingItem) {
	now := m.now()
	for _, it := range items {
		if it == nil {
			continue
		}
		readyAt := it.ReadyAt
		if readyAt.IsZero() || !readyAt.After(now) {
			readyAt = now.Add(u115MonitorTransientRetryBackoff(it.RetryCount))
		}
		if cur, exists := m.pending[it.DedupKey]; exists {
			if it.RetryCount > cur.RetryCount {
				cur.RetryCount = it.RetryCount
			}
			if cur.ReadyAt.Before(readyAt) {
				cur.ReadyAt = readyAt
			}
			continue
		}
		cp := *it
		cp.ReadyAt = readyAt
		m.pending[cp.DedupKey] = &cp
		if cp.CloudPath != "" {
			m.pathIndex[strings.ToLower(cp.CloudPath)] = cp.DedupKey
		}
	}
	m.armTimerLocked(now)
}

// FlushNow 忽略剩余稳定窗口，立即处理队列中全部待处理项（供手动触发目录监控及测试使用）。
func (m *u115DirectoryMonitor) FlushNow(ctx context.Context) (u115MonitorFlushStats, error) {
	return m.flush(ctx, true)
}

// FlushDue 处理已过延迟稳定窗口的 115 待整理项；冷却期暂缓不丢弃。
func (m *u115DirectoryMonitor) FlushDue(ctx context.Context) (u115MonitorFlushStats, error) {
	return m.flush(ctx, false)
}

func (m *u115DirectoryMonitor) flush(ctx context.Context, forceAll bool) (u115MonitorFlushStats, error) {
	var stats u115MonitorFlushStats
	if m == nil || m.deps.DB == nil || m.deps.TransferChain == nil {
		return stats, nil
	}
	if !api.IsCloudSuiteEnabled(ctx, m.deps.DB) {
		return stats, nil
	}

	m.flushMu.Lock()
	defer m.flushMu.Unlock()

	now := m.now()

	// 先检查 115 风控冷却守卫：冷却期内暂缓待处理项，绝不丢弃或高频重试
	if cooling, until, reason := checkTransferCloudGuard(m.deps); cooling {
		m.mu.Lock()
		dueCount := 0
		resumeAt := until.Add(3 * time.Second)
		if until.IsZero() || !resumeAt.After(now) {
			resumeAt = now.Add(60 * time.Second)
		}
		for _, it := range m.pending {
			if forceAll || !now.Before(it.ReadyAt) {
				dueCount++
				it.ReadyAt = resumeAt
			}
		}
		stats.PendingLeft = len(m.pending)
		shouldLog := dueCount > 0 && (m.lastGuardLogAt.IsZero() || now.Sub(m.lastGuardLogAt) >= 30*time.Second)
		if shouldLog {
			m.lastGuardLogAt = now
		}
		m.armTimerLocked(now)
		m.mu.Unlock()
		stats.Deferred = dueCount
		if shouldLog && m.deps.Logger != nil {
			m.deps.Logger.InfoContext(ctx, fmt.Sprintf("115 风控冷却中（预计 %s 恢复），暂缓 %d 个云盘目录监控待整理项", until.Format("15:04:05"), dueCount),
				"deferred", dueCount, "reason", reason)
		}
		return stats, nil
	}

	// 取出本轮到期项
	m.mu.Lock()
	var batch []*u115PendingItem
	for k, it := range m.pending {
		if forceAll || !now.Before(it.ReadyAt) {
			cp := *it
			batch = append(batch, &cp)
			delete(m.pending, k)
			if it.CloudPath != "" && m.pathIndex[strings.ToLower(it.CloudPath)] == k {
				delete(m.pathIndex, strings.ToLower(it.CloudPath))
			}
		}
	}
	if len(m.pending) > 0 {
		m.armTimerLocked(now)
	}
	m.mu.Unlock()

	if len(batch) == 0 {
		stats.PendingLeft = m.PendingCount()
		return stats, nil
	}

	sort.Slice(batch, func(i, j int) bool {
		if batch[i].IsDir != batch[j].IsDir {
			return batch[i].IsDir // 先展开目录，便于与单文件合并去重及复用目录预加载缓存
		}
		return batch[i].CloudPath < batch[j].CloudPath
	})

	plan := collectU115DirectoryMonitorScanPlan(ctx, m.deps.DB, m.deps.DefaultStrmRoot, m.deps.DefaultRedirectBaseURL)
	m.logOverlapsThrottled(ctx, plan.SkippedOverlaps)
	if len(plan.WatchRoots) == 0 {
		stats.PendingLeft = m.PendingCount()
		return stats, nil
	}

	rtCfg := api.LoadStrmRuntimeConfig(ctx, m.deps.DB, m.deps.DefaultStrmRoot, m.deps.DefaultRedirectBaseURL)
	stagingPrefixes := append([]string(nil), rtCfg.StagingPrefixes...)
	stateStore := getU115MonitorStateStore(m.deps.DB)
	if err := stateStore.ensureLoaded(ctx, m.deps.DB); err != nil {
		// 状态表读取失败 Fail-Closed：放回 pending 下轮重试，避免重复整理
		m.mu.Lock()
		m.deferItemsLocked(batch, now.Add(30*time.Second))
		stats.PendingLeft = len(m.pending)
		m.mu.Unlock()
		return stats, fmt.Errorf("115 目录监控加载已处理状态失败: %w", err)
	}

	preloadedDirEntries := make(map[string][]cloud115.FileItem)
	candidatesByKey := make(map[string]u115VideoCandidate, len(batch))
	candPathToKey := make(map[string]string, len(batch))
	var deferredItems []*u115PendingItem
	var retryItems []*u115PendingItem

	addCandidate := func(c u115VideoCandidate) {
		normPath := normalizeU115CloudMonitorPath(c.Path)
		if normPath == "" || normPath == "/" {
			return
		}
		base := path.Base(normPath)
		if strings.HasPrefix(base, ".") || !chain.IsSupportedLocalVideoExt(path.Ext(base)) {
			return
		}
		if strings.Contains(strings.ToUpper(normPath), "/BDMV/") {
			return
		}
		matchedRoot, ok := matchU115MonitorRoot(normPath, plan)
		if !ok {
			return
		}
		c.Path = normPath
		if c.Name == "" {
			c.Name = base
		}
		c.ParentDir = normalizeU115CloudMonitorPath(path.Dir(normPath))
		c.ScanRoot = matchedRoot

		key := u115PendingDedupKey(c.FileID, c.PickCode, c.SHA1, normPath)
		lp := strings.ToLower(normPath)
		if prevKey, exists := candPathToKey[lp]; exists && prevKey != key {
			if prev, ok := candidatesByKey[prevKey]; ok {
				if c.FileID == "" {
					c.FileID = prev.FileID
				}
				if c.PickCode == "" {
					c.PickCode = prev.PickCode
				}
				if c.SHA1 == "" {
					c.SHA1 = prev.SHA1
				}
				if c.Size <= 0 {
					c.Size = prev.Size
				}
				if c.ParentCID == "" {
					c.ParentCID = prev.ParentCID
				}
				if len(prev.ScanRoot) > len(c.ScanRoot) {
					c.ScanRoot = prev.ScanRoot
				}
				if prev.RetryCount > c.RetryCount {
					c.RetryCount = prev.RetryCount
				}
				delete(candidatesByKey, prevKey)
			}
		}
		if prev, dup := candidatesByKey[key]; dup {
			if c.FileID == "" {
				c.FileID = prev.FileID
			}
			if c.PickCode == "" {
				c.PickCode = prev.PickCode
			}
			if c.SHA1 == "" {
				c.SHA1 = prev.SHA1
			}
			if c.Size <= 0 {
				c.Size = prev.Size
			}
			if c.ParentCID == "" {
				c.ParentCID = prev.ParentCID
			}
			if len(prev.ScanRoot) > len(c.ScanRoot) {
				c.ScanRoot = prev.ScanRoot
			}
			if prev.RetryCount > c.RetryCount {
				c.RetryCount = prev.RetryCount
			}
		}
		candidatesByKey[key] = c
		candPathToKey[lp] = key
	}

	// Step 1: 展开目录项并汇总所有视频候选（同批合并去重）
	for _, it := range batch {
		if ctx.Err() != nil {
			deferredItems = append(deferredItems, it)
			continue
		}
		if _, ok := matchU115MonitorRoot(it.CloudPath, plan); !ok {
			continue
		}
		if !it.IsDir {
			addCandidate(u115VideoCandidate{
				FileID:     it.RemoteFileID,
				PickCode:   it.PickCode,
				SHA1:       it.SHA1,
				Path:       it.CloudPath,
				Name:       path.Base(it.CloudPath),
				Size:       it.FileSize,
				ParentCID:  it.ParentCID,
				ScanRoot:   it.MatchedRoot,
				RetryCount: it.RetryCount,
			})
			continue
		}

		expanded, expandErr := m.expandU115DirectoryCandidates(ctx, it, preloadedDirEntries)
		if expandErr != nil {
			if errors.Is(expandErr, errU115MonitorDeferred) || isCloud115GuardError(expandErr) {
				deferredItems = append(deferredItems, it)
				continue
			}
			stats.Failed++
			if it.RetryCount < u115MonitorMaxTransientRetries {
				retryCopy := *it
				retryCopy.RetryCount++
				retryCopy.ReadyAt = m.now().Add(u115MonitorTransientRetryBackoff(retryCopy.RetryCount))
				retryItems = append(retryItems, &retryCopy)
			}
			if m.deps.Logger != nil {
				m.deps.Logger.WarnContext(ctx, "115 目录监控展开目录失败", "dir", it.CloudPath, "retry_count", it.RetryCount, "error", expandErr.Error())
			}
			continue
		}
		for _, c := range expanded {
			addCandidate(c)
		}
	}

	if len(candidatesByKey) == 0 {
		if len(deferredItems) > 0 || len(retryItems) > 0 {
			_, until, _ := checkTransferCloudGuard(m.deps)
			m.mu.Lock()
			if len(deferredItems) > 0 {
				m.deferItemsLocked(deferredItems, until.Add(3*time.Second))
			}
			if len(retryItems) > 0 {
				m.requeueRetryItemsLocked(retryItems)
			}
			stats.Deferred += len(deferredItems) + len(retryItems)
			stats.PendingLeft = len(m.pending)
			m.mu.Unlock()
		} else {
			stats.PendingLeft = m.PendingCount()
		}
		return stats, nil
	}

	// Step 2: 正片除杂（Sample/Menu/NCOP/NCED/PV）与用户整理屏蔽词过滤
	rawList := make([]u115VideoCandidate, 0, len(candidatesByKey))
	for _, c := range candidatesByKey {
		rawList = append(rawList, c)
	}
	sort.Slice(rawList, func(i, j int) bool { return rawList[i].Path < rawList[j].Path })

	pathsByRoot := make(map[string][]string)
	for _, c := range rawList {
		pathsByRoot[c.ScanRoot] = append(pathsByRoot[c.ScanRoot], c.Path)
	}
	featureKept := make(map[string]struct{}, len(rawList))
	for root, paths := range pathsByRoot {
		for _, kp := range chain.FilterFeatureVideoFiles(paths, root) {
			featureKept[kp] = struct{}{}
		}
	}
	excludeMatcher := chain.LoadTransferExcludeMatcher(ctx, m.deps.DB, asSlogLogger(m.deps.Logger))

	filtered := make([]u115VideoCandidate, 0, len(rawList))
	candPaths := make([]string, 0, len(rawList))
	for _, c := range rawList {
		if _, ok := featureKept[c.Path]; !ok {
			stats.Excluded++
			if m.deps.Logger != nil {
				m.deps.Logger.DebugContext(ctx, "115 目录监控过滤内置噪音视频文件", "file", c.Name, "path", c.Path)
			}
			continue
		}
		if matched, rule := excludeMatcher.Match(c.Path, c.ScanRoot); matched {
			stats.Excluded++
			if m.deps.Logger != nil {
				m.deps.Logger.InfoContext(ctx, "115 目录监控命中整理屏蔽词，已跳过文件", "file", c.Name, "path", c.Path, "rule", rule)
			}
			continue
		}
		filtered = append(filtered, c)
		candPaths = append(candPaths, c.Path)
	}

	// Step 3: 复用 transferhistory 历史成功记录查重（兼容重启与手动整理过的同路径文件）
	var succeededSrcs map[string]bool
	if len(candPaths) > 0 {
		sMap, herr := m.deps.DB.FindSucceededTransferSrcs(ctx, candPaths)
		if herr != nil {
			// Fail-Closed：查重失败放回 pending 延后重试
			requeue := make([]*u115PendingItem, 0, len(filtered)+len(deferredItems))
			requeue = append(requeue, deferredItems...)
			for _, c := range filtered {
				requeue = append(requeue, candidateToPendingItem(c, now))
			}
			m.mu.Lock()
			m.deferItemsLocked(requeue, now.Add(30*time.Second))
			stats.Deferred += len(requeue)
			stats.PendingLeft = len(m.pending)
			m.mu.Unlock()
			return stats, fmt.Errorf("115 目录监控查询历史成功记录失败: %w", herr)
		}
		succeededSrcs = sMap
	}

	usedBatchRelPaths := make(map[string]int, len(filtered))
	var endBatchScope func()
	if len(filtered) > 1 {
		endBatchScope = m.deps.TransferChain.BeginBatchScope()
	}
	defer func() {
		if endBatchScope != nil {
			endBatchScope()
		}
	}()

	// Step 4: 逐文件执行云端整理（完整复用识别、规则匹配、重命名、刮削、移动与 STRM 生成闭环）
	// 历史补录走批量事务提交避免循环写放大；真实转移成功后立即单文件增量落盘保留崩溃恢复能力。
	var backfillBatch []u115MonitorProcessedEntry
	flushBackfill := func() {
		if len(backfillBatch) == 0 {
			return
		}
		_ = stateStore.recordProcessedBatch(context.WithoutCancel(ctx), m.deps.DB, backfillBatch)
		backfillBatch = backfillBatch[:0]
	}
	defer flushBackfill()

	for idx, cand := range filtered {
		if ctx.Err() != nil {
			for _, rem := range filtered[idx:] {
				deferredItems = append(deferredItems, candidateToPendingItem(rem, now))
			}
			break
		}
		if cooling, _, _ := checkTransferCloudGuard(m.deps); cooling {
			for _, rem := range filtered[idx:] {
				deferredItems = append(deferredItems, candidateToPendingItem(rem, now))
			}
			break
		}
		if m.deps.TransferChain.HasActiveSrcPath(cand.Path) {
			stats.Skipped++
			continue
		}

		// 内存自循环防回环二次检查
		m.mu.Lock()
		isSelf := m.isRecentSelfOpLocked(m.now(), cand.FileID, cand.PickCode, cand.SHA1, cand.Path)
		m.mu.Unlock()
		if isSelf {
			stats.Skipped++
			continue
		}

		// 持久化状态幂等检查
		processed, hadPriorState, perr := stateStore.isProcessed(ctx, m.deps.DB, cand.FileID, cand.PickCode, cand.SHA1, cand.Path, cand.Size)
		if perr != nil {
			deferredItems = append(deferredItems, candidateToPendingItem(cand, now))
			continue
		}
		if processed {
			stats.Skipped++
			continue
		}

		// transferhistory 历史成功路径补录并跳过：
		// 仅对首次进入状态表（!hadPriorState）的路径按历史记录补录跳过；若状态表已记录旧 RemoteFileID 且本次为新对象重转存则放行整理。
		srcKey := db.NormalizeTransferSrcKey(cand.Path)
		if !hadPriorState && (succeededSrcs[srcKey] || succeededSrcs[cand.Path]) {
			backfillBatch = append(backfillBatch, u115MonitorProcessedEntry{
				RemoteFileID: cand.FileID,
				PickCode:     cand.PickCode,
				SHA1:         cand.SHA1,
				Path:         cand.Path,
				Size:         cand.Size,
				ProcessedAt:  m.now().Unix(),
			})
			if len(backfillBatch) >= u115MonitorBackfillBatch {
				flushBackfill()
			}
			stats.Skipped++
			continue
		}

		// 若 cloud_file_cache 证实该 RemoteFileID 已迁移至媒体库/非当前源路径，避免对陈旧事件重复整理
		if cand.FileID != "" {
			if cached, cerr := m.deps.DB.GetCloudFileCacheByID(ctx, "u115", cand.FileID); cerr == nil && cached != nil {
				cachedPath := normalizeU115CloudMonitorPath(cached.CloudPath)
				if cachedPath != "" && cachedPath != cand.Path {
					if _, stillUnderWatch := matchU115MonitorRoot(cachedPath, plan); !stillUnderWatch {
						stats.Skipped++
						continue
					}
					cand.Path = cachedPath
					cand.Name = path.Base(cachedPath)
					cand.ParentDir = normalizeU115CloudMonitorPath(path.Dir(cachedPath))
				}
				if cand.PickCode == "" {
					cand.PickCode = strings.TrimSpace(cached.PickCode)
				}
				if cand.SHA1 == "" {
					cand.SHA1 = strings.TrimSpace(cached.SHA1)
				}
				if cand.Size <= 0 && cached.FileSize > 0 {
					cand.Size = cached.FileSize
				}
				if cand.ParentCID == "" {
					cand.ParentCID = strings.TrimSpace(cached.ParentCID)
				}
			}
		}

		// 缺失 RemoteFileID 时受控核验一次云端元数据（防无 FileID 无法调用 Rename/Move）
		if cand.FileID == "" && m.deps.Cloud115 != nil {
			item, serr := m.deps.Cloud115.GetItemStrict(ctx, cand.Path)
			if serr != nil {
				if errors.Is(serr, cloud115.ErrNotFound) {
					stats.Skipped++
					continue
				}
				if isCloud115GuardError(serr) {
					for _, rem := range filtered[idx:] {
						deferredItems = append(deferredItems, candidateToPendingItem(rem, now))
					}
					break
				}
				stats.Failed++
				if cand.RetryCount < u115MonitorMaxTransientRetries {
					retryIt := candidateToPendingItem(cand, m.now())
					retryIt.RetryCount = cand.RetryCount + 1
					retryIt.ReadyAt = m.now().Add(u115MonitorTransientRetryBackoff(retryIt.RetryCount))
					retryItems = append(retryItems, retryIt)
				}
				if m.deps.Logger != nil {
					m.deps.Logger.WarnContext(ctx, "115 目录监控查询云端文件元数据失败", "path", cand.Path, "retry_count", cand.RetryCount, "error", serr.Error())
				}
				continue
			}
			if item == nil || item.IsDir {
				stats.Skipped++
				continue
			}
			cand.FileID = strings.TrimSpace(item.FileID)
			if cand.PickCode == "" {
				cand.PickCode = strings.TrimSpace(item.PickCode)
			}
			if cand.SHA1 == "" {
				cand.SHA1 = strings.TrimSpace(item.SHA1)
			}
			if cand.Size <= 0 {
				cand.Size = item.Size
			}
			if cand.ParentCID == "" {
				cand.ParentCID = strings.TrimSpace(item.ParentCID)
			}
		}
		if cand.FileID == "" {
			stats.Failed++
			if m.deps.Logger != nil {
				m.deps.Logger.WarnContext(ctx, "115 目录监控缺少云端 file_id，跳过整理", "path", cand.Path)
			}
			continue
		}

		// 识别媒体信息 + 有效外部元数据护栏 + 剧集重映射 Hook + 二级分类
		parsed, media, metaErr := m.recognizeU115Candidate(ctx, cand)
		if parsed == nil {
			stats.Failed++
			if m.deps.Logger != nil {
				m.deps.Logger.WarnContext(ctx, "115 目录监控无法识别文件名，跳过整理", "file", cand.Name, "path", cand.Path)
			}
			continue
		}
		if !media.HasValidExternalMetadata() {
			reason := buildUnrecognizedMetadataBlockReason(metaErr)
			stats.Failed++
			isTransientMetaErr := metaErr != nil && !errors.Is(metaErr, metadata.ErrNoMetadataResult)
			if !isTransientMetaErr || cand.RetryCount == 0 {
				displayMedia := buildUnrecognizedDisplayMedia(parsed, cand.Name)
				season, hasSeason, episodes := extractSeasonEpisodesForBlockedTask(parsed, displayMedia)
				m.deps.TransferChain.RecordBlockedFailure(ctx, chain.TransferTask{
					SrcStorage:      "u115",
					SrcPath:         cand.Path,
					SrcRemoteFileID: cand.FileID,
					SrcPickCode:     cand.PickCode,
					DestStorage:     "u115",
					StorageSlug:     "u115",
					Mode:            chain.TransferModeCloud115Move,
					Media:           displayMedia,
					Parsed:          parsed,
					Season:          season,
					HasSeason:       hasSeason,
					Episodes:        episodes,
					EpisodeGroup:    strings.TrimSpace(parsed.EpisodeGroup),
					FileSize:        cand.Size,
					TransferSource:  "organize",
					SkipBlacklist:   true,
				}, reason)
			}
			if isTransientMetaErr && cand.RetryCount < u115MonitorMaxTransientRetries {
				retryIt := candidateToPendingItem(cand, m.now())
				retryIt.RetryCount = cand.RetryCount + 1
				retryIt.ReadyAt = m.now().Add(u115MonitorTransientRetryBackoff(retryIt.RetryCount))
				retryItems = append(retryItems, retryIt)
			}
			if m.deps.Logger != nil {
				m.deps.Logger.WarnContext(ctx, "115 目录监控元数据识别失败，已阻止云端改名、移动及 STRM 入库",
					"file", cand.Name,
					"path", cand.Path,
					"remote_file_id", cand.FileID,
					"retry_count", cand.RetryCount,
					"transient", isTransientMetaErr,
					"error", reason,
				)
			}
			continue
		}

		mediaCat := strings.TrimSpace(media.Category)
		if mediaCat == "" && m.deps.CategoryMatcher != nil {
			mediaCat = strings.TrimSpace(m.deps.CategoryMatcher.MatchMediaInfo(media))
			if mediaCat != "" {
				media.Category = mediaCat
			}
		}

		pol, matchedRule := resolveU115MonitorDirectoryPolicy(ctx, m.deps.DB, cand.Path, media.Type, mediaCat, stagingPrefixes, plan)
		if !matchedRule {
			stats.Skipped++
			if m.deps.Logger != nil {
				m.deps.Logger.WarnContext(ctx, "115 目录监控未找到有效的 115 目标媒体库规则（或目标与监控目录冲突），已跳过",
					"file", cand.Name, "path", cand.Path, "media_type", string(media.Type), "category", mediaCat)
			}
			continue
		}

		rel, relErr := m.buildTargetRelPath(ctx, parsed, media, cand, pol)
		if relErr != nil {
			stats.Failed++
			if m.deps.Logger != nil {
				m.deps.Logger.WarnContext(ctx, "115 目录监控生成目标路径失败，跳过文件", "file", cand.Name, "error", relErr.Error())
			}
			continue
		}
		rel = ensureUniqueBatchRelPath(rel, usedBatchRelPaths, cand.Path, cand.ScanRoot)

		// 目标路径二次防自循环校验：绝不允许整理产物落回任何 115 监控目录内
		targetCloudPath := normalizeU115CloudMonitorPath(path.Join(pol.DestRoot, rel.String()))
		if _, loopsBack := matchU115MonitorRoot(targetCloudPath, plan); loopsBack {
			stats.Skipped++
			if m.deps.Logger != nil {
				m.deps.Logger.WarnContext(ctx, "115 目录监控目标路径落回监控目录，已阻断以防自循环",
					"src", cand.Path, "target", targetCloudPath)
			}
			continue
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

		companions := m.collectCloudCompanions(ctx, cand, rel.Base(), preloadedDirEntries)
		sourceRoot := pol.SourceRoot
		if sourceRoot == "" {
			sourceRoot = cand.ScanRoot
		}

		// 整理前先登记在途防回环指纹，防止云端 Rename/Move 过程中触发的 LifeEvent 重新入队
		inFlightKeys := m.beginSelfOp(cand.FileID, cand.PickCode, cand.SHA1, cand.Path, targetCloudPath)
		out, execErr := m.deps.TransferChain.Execute(ctx, chain.TransferTask{
			SrcStorage:      "u115",
			SrcPath:         cand.Path,
			SrcRemoteFileID: cand.FileID,
			SrcPickCode:     cand.PickCode,
			DestStorage:     "u115",
			DestRoot:        pol.DestRoot,
			StorageSlug:     "u115",
			MediaRelPath:    rel,
			Mode:            chain.TransferModeCloud115Move,
			SourceRoot:      sourceRoot,
			OverwriteMode:   pol.OverwriteMode,
			Scraping:        pol.Scraping,
			SkipStrm:        pol.SkipStrm,
			CompanionFiles:  companions,
			StagingPrefixes: stagingPrefixes,
			Media:           media,
			Parsed:          parsed,
			Season:          season,
			HasSeason:       hasSeason,
			Episodes:        episodes,
			EpisodeGroup:    strings.TrimSpace(parsed.EpisodeGroup),
			FileSize:        cand.Size,
			TransferSource:  "organize",
		})
		if execErr != nil {
			if isCloud115GuardError(execErr) {
				m.finishSelfOp(inFlightKeys, false, "", "", "", "", "")
				for _, rem := range filtered[idx:] {
					deferredItems = append(deferredItems, candidateToPendingItem(rem, now))
				}
				break
			}
			m.finishSelfOp(inFlightKeys, false, "", "", "", "", "")
			stats.Failed++
			if cand.RetryCount < u115MonitorMaxTransientRetries {
				retryIt := candidateToPendingItem(cand, m.now())
				retryIt.RetryCount = cand.RetryCount + 1
				retryIt.ReadyAt = m.now().Add(u115MonitorTransientRetryBackoff(retryIt.RetryCount))
				retryItems = append(retryItems, retryIt)
			}
			if m.deps.Logger != nil {
				m.deps.Logger.WarnContext(ctx, "115 目录监控整理文件失败", "file", cand.Name, "path", cand.Path, "retry_count", cand.RetryCount, "error", execErr.Error())
			}
			continue
		}

		finalDest := targetCloudPath
		finalFID := cand.FileID
		finalPC := cand.PickCode
		if out != nil {
			if cp := normalizeU115CloudMonitorPath(firstNonEmptyWiring(out.CloudPath, out.DestPath)); cp != "" {
				finalDest = cp
			}
			if fid := strings.TrimSpace(out.RemoteFileID); fid != "" {
				finalFID = fid
			}
			if pc := strings.TrimSpace(out.PickCode); pc != "" {
				finalPC = pc
			}
		}
		m.finishSelfOp(inFlightKeys, true, finalFID, finalPC, cand.SHA1, cand.Path, finalDest)

		if out != nil && out.Status {
			stats.Processed++
			_ = stateStore.recordProcessed(context.WithoutCancel(ctx), m.deps.DB, u115MonitorProcessedEntry{
				RemoteFileID: finalFID,
				PickCode:     finalPC,
				SHA1:         cand.SHA1,
				Path:         cand.Path,
				DestPath:     finalDest,
				Size:         cand.Size,
				ProcessedAt:  m.now().Unix(),
			})
		}
	}
	flushBackfill()

	if len(deferredItems) > 0 || len(retryItems) > 0 {
		_, until, _ := checkTransferCloudGuard(m.deps)
		resumeAt := until.Add(3 * time.Second)
		if until.IsZero() || !resumeAt.After(m.now()) {
			resumeAt = m.now().Add(60 * time.Second)
		}
		m.mu.Lock()
		if len(deferredItems) > 0 {
			m.deferItemsLocked(deferredItems, resumeAt)
		}
		if len(retryItems) > 0 {
			m.requeueRetryItemsLocked(retryItems)
		}
		stats.Deferred += len(deferredItems) + len(retryItems)
		stats.PendingLeft = len(m.pending)
		m.mu.Unlock()
	} else {
		stats.PendingLeft = m.PendingCount()
	}

	if m.deps.EventBus != nil && stats.Processed > 0 {
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_ = m.deps.EventBus.WaitIdle(waitCtx)
		cancel()
	}

	if m.deps.Logger != nil && (stats.Processed > 0 || stats.Deferred > 0 || stats.Failed > 0) {
		m.deps.Logger.InfoContext(ctx, fmt.Sprintf("115 云盘目录监控处理完成：入库 %d / 跳过 %d / 屏蔽 %d / 暂缓 %d / 失败 %d",
			stats.Processed, stats.Skipped, stats.Excluded, stats.Deferred, stats.Failed),
			"processed", stats.Processed,
			"skipped", stats.Skipped,
			"excluded", stats.Excluded,
			"deferred", stats.Deferred,
			"failed", stats.Failed,
			"pending_left", stats.PendingLeft,
		)
	}
	return stats, nil
}

func candidateToPendingItem(c u115VideoCandidate, now time.Time) *u115PendingItem {
	key := u115PendingDedupKey(c.FileID, c.PickCode, c.SHA1, c.Path)
	return &u115PendingItem{
		DedupKey:     key,
		RemoteFileID: c.FileID,
		PickCode:     c.PickCode,
		SHA1:         c.SHA1,
		CloudPath:    c.Path,
		ParentCID:    c.ParentCID,
		FileSize:     c.Size,
		IsDir:        false,
		MatchedRoot:  c.ScanRoot,
		RetryCount:   c.RetryCount,
		FirstSeenAt:  now,
		LastEventAt:  now,
		ReadyAt:      now,
	}
}

// expandU115DirectoryCandidates 展开整文件夹转存/移入的 115 目录：
// 1. 优先复用本地 cloud_file_cache 有界 BFS（零 API 消耗）；
// 2. 缓存缺失时在非风控冷却期通过 P2 限流 ListDirLimited 受控列举并回填缓存，严禁全盘扫描。
func (m *u115DirectoryMonitor) expandU115DirectoryCandidates(
	ctx context.Context,
	it *u115PendingItem,
	preloadedDirEntries map[string][]cloud115.FileItem,
) ([]u115VideoCandidate, error) {
	dirPath := normalizeU115CloudMonitorPath(it.CloudPath)
	dirID := strings.TrimSpace(it.RemoteFileID)

	// 尝试从本地 cloud_file_cache 反查缺失的 dirID
	if dirID == "" && m.deps.DB != nil {
		for _, cand := range []string{dirPath, dirPath + "/"} {
			if rec, err := m.deps.DB.GetCloudFileCacheByPath(ctx, "u115", cand); err == nil && rec != nil && rec.IsDir {
				dirID = strings.TrimSpace(rec.RemoteFileID)
				break
			}
		}
	}

	// 路径 1：优先复用本地 cloud_file_cache（零 115 API 消耗）
	if dirID != "" && m.deps.DB != nil {
		cachedCands, hasAnyChild := m.expandFromCloudFileCache(ctx, dirID, dirPath, it.MatchedRoot, preloadedDirEntries)
		if hasAnyChild {
			return cachedCands, nil
		}
	}

	// 路径 2：缓存缺失时按需受控列举 115 目录（受风控守卫与 P2 限流保护）
	if m.deps.Cloud115 == nil {
		return nil, nil
	}
	if cooling, _, _ := checkTransferCloudGuard(m.deps); cooling {
		return nil, errU115MonitorDeferred
	}
	if dirID == "" {
		item, err := m.deps.Cloud115.GetItemStrict(ctx, dirPath)
		if err != nil {
			if errors.Is(err, cloud115.ErrNotFound) {
				return nil, nil
			}
			if isCloud115GuardError(err) {
				return nil, errU115MonitorDeferred
			}
			return nil, err
		}
		if item == nil || !item.IsDir {
			return nil, nil
		}
		dirID = strings.TrimSpace(item.FileID)
	}
	if dirID == "" || dirID == "0" {
		return nil, nil
	}
	return m.expandFromCloud115API(ctx, dirID, dirPath, it.MatchedRoot, preloadedDirEntries)
}

func (m *u115DirectoryMonitor) expandFromCloudFileCache(
	ctx context.Context,
	rootCID, rootPath, scanRoot string,
	preloadedDirEntries map[string][]cloud115.FileItem,
) ([]u115VideoCandidate, bool) {
	type dirNode struct {
		cid   string
		path  string
		depth int
	}
	queue := []dirNode{{cid: rootCID, path: rootPath, depth: 0}}
	visited := map[string]bool{rootCID: true}
	var (
		out                []u115VideoCandidate
		hasBDMV            bool
		hasUncachedSubdir  bool
		scannedDirs        int
	)

	for len(queue) > 0 && scannedDirs < u115MonitorMaxExpandDirs && len(out) < u115MonitorMaxExpandFiles {
		if ctx.Err() != nil {
			hasUncachedSubdir = true
			break
		}
		cur := queue[0]
		queue = queue[1:]
		scannedDirs++

		children, err := m.deps.DB.ListCloudFileCacheChildren(ctx, "u115", cur.cid)
		if err != nil || len(children) == 0 {
			if cur.depth > 0 {
				hasUncachedSubdir = true
			}
			continue
		}

		// 检查 BDMV 蓝光原盘结构，严禁拆散内部流文件
		isBDMV := false
		for _, ch := range children {
			name := path.Base(strings.TrimSuffix(normalizeU115CloudMonitorPath(ch.CloudPath), "/"))
			if ch.IsDir && strings.EqualFold(name, "BDMV") {
				isBDMV = true
				hasBDMV = true
				break
			}
		}
		if isBDMV {
			continue
		}

		siblings := make([]cloud115.FileItem, 0, len(children))
		for _, ch := range children {
			chPath := normalizeU115CloudMonitorPath(ch.CloudPath)
			if chPath == "" || chPath == "/" {
				continue
			}
			name := path.Base(chPath)
			if name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			siblings = append(siblings, cloud115.FileItem{
				Storage:   "u115",
				FileID:    strings.TrimSpace(ch.RemoteFileID),
				ParentCID: cur.cid,
				PickCode:  strings.TrimSpace(ch.PickCode),
				Name:      name,
				Path:      chPath,
				SHA1:      strings.TrimSpace(ch.SHA1),
				Size:      ch.FileSize,
				IsDir:     ch.IsDir,
			})
			if ch.IsDir {
				if strings.EqualFold(name, "BDMV") || strings.EqualFold(name, "CERTIFICATE") {
					continue
				}
				cid := strings.TrimSpace(ch.RemoteFileID)
				if cid == "" {
					hasUncachedSubdir = true
					continue
				}
				if !visited[cid] {
					if cur.depth+1 < u115MonitorMaxExpandDepth {
						visited[cid] = true
						queue = append(queue, dirNode{cid: cid, path: chPath, depth: cur.depth + 1})
					} else {
						hasUncachedSubdir = true
					}
				}
				continue
			}
			if !chain.IsSupportedLocalVideoExt(path.Ext(name)) {
				continue
			}
			out = append(out, u115VideoCandidate{
				FileID:    strings.TrimSpace(ch.RemoteFileID),
				PickCode:  strings.TrimSpace(ch.PickCode),
				SHA1:      strings.TrimSpace(ch.SHA1),
				Path:      chPath,
				Name:      name,
				Size:      ch.FileSize,
				ParentCID: cur.cid,
				ParentDir: cur.path,
				ScanRoot:  scanRoot,
			})
			if len(out) >= u115MonitorMaxExpandFiles {
				break
			}
		}
		if len(siblings) > 0 && preloadedDirEntries != nil {
			preloadedDirEntries[cur.path] = siblings
		}
	}
	if len(queue) > 0 {
		hasUncachedSubdir = true
	}
	// 仅当缓存子树完整（无未缓存子项的子目录）且确认命中视频文件或 BDMV 蓝光原盘时才短路跳过 API 列举，
	// 防止仅缓存了空子目录或封面图导致整目录视频被静默漏整理。
	cacheComplete := !hasUncachedSubdir && (len(out) > 0 || hasBDMV)
	return out, cacheComplete
}

func (m *u115DirectoryMonitor) expandFromCloud115API(
	ctx context.Context,
	rootCID, rootPath, scanRoot string,
	preloadedDirEntries map[string][]cloud115.FileItem,
) ([]u115VideoCandidate, error) {
	type dirNode struct {
		cid   string
		path  string
		depth int
	}
	queue := []dirNode{{cid: rootCID, path: rootPath, depth: 0}}
	visited := map[string]bool{rootCID: true}
	var (
		out         []u115VideoCandidate
		cacheBatch  []db.CloudFileCacheRecord
		scannedDirs int
	)

	for len(queue) > 0 && scannedDirs < u115MonitorMaxExpandDirs && len(out) < u115MonitorMaxExpandFiles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cooling, _, _ := checkTransferCloudGuard(m.deps); cooling {
			return nil, errU115MonitorDeferred
		}
		cur := queue[0]
		queue = queue[1:]
		scannedDirs++

		entries, err := m.deps.Cloud115.ListDirLimited(ctx, domain.QoSP2Backfill, cur.cid, cur.path, u115MonitorMaxExpandFiles)
		if err != nil {
			if isCloud115GuardError(err) {
				return nil, errU115MonitorDeferred
			}
			return nil, err
		}
		if preloadedDirEntries != nil {
			preloadedDirEntries[cur.path] = entries
		}

		now := m.now()
		for _, ent := range entries {
			if strings.TrimSpace(ent.FileID) == "" {
				continue
			}
			entPath := normalizeU115CloudMonitorPath(ent.Path)
			if entPath == "" || entPath == "/" {
				entPath = normalizeU115CloudMonitorPath(path.Join(cur.path, strings.TrimSpace(ent.Name)))
			}
			cachePath := entPath
			if ent.IsDir && cachePath != "/" && !strings.HasSuffix(cachePath, "/") {
				cachePath += "/"
			}
			cacheBatch = append(cacheBatch, db.CloudFileCacheRecord{
				StorageSlug:  "u115",
				RemoteFileID: strings.TrimSpace(ent.FileID),
				ParentCID:    cur.cid,
				PickCode:     strings.TrimSpace(ent.PickCode),
				CloudPath:    cachePath,
				SHA1:         strings.TrimSpace(ent.SHA1),
				FileSize:     ent.Size,
				IsDir:        ent.IsDir,
				UpdatedAt:    now,
			})
		}

		isBDMV := false
		for _, ent := range entries {
			if ent.IsDir && strings.EqualFold(strings.TrimSpace(ent.Name), "BDMV") {
				isBDMV = true
				break
			}
		}
		if isBDMV {
			continue
		}

		var subDirs []dirNode
		for _, ent := range entries {
			name := strings.TrimSpace(ent.Name)
			if name == "" {
				name = path.Base(normalizeU115CloudMonitorPath(ent.Path))
			}
			if name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			entPath := normalizeU115CloudMonitorPath(ent.Path)
			if entPath == "" || entPath == "/" || path.Base(entPath) != name {
				entPath = normalizeU115CloudMonitorPath(path.Join(cur.path, name))
			}
			if ent.IsDir {
				if strings.EqualFold(name, "BDMV") || strings.EqualFold(name, "CERTIFICATE") {
					continue
				}
				if cid := strings.TrimSpace(ent.FileID); cid != "" && !visited[cid] && cur.depth+1 < u115MonitorMaxExpandDepth {
					visited[cid] = true
					subDirs = append(subDirs, dirNode{cid: cid, path: entPath, depth: cur.depth + 1})
				}
				continue
			}
			if !chain.IsSupportedLocalVideoExt(path.Ext(name)) {
				continue
			}
			out = append(out, u115VideoCandidate{
				FileID:    strings.TrimSpace(ent.FileID),
				PickCode:  strings.TrimSpace(ent.PickCode),
				SHA1:      strings.TrimSpace(ent.SHA1),
				Path:      entPath,
				Name:      name,
				Size:      ent.Size,
				ParentCID: cur.cid,
				ParentDir: cur.path,
				ScanRoot:  scanRoot,
			})
			if len(out) >= u115MonitorMaxExpandFiles {
				break
			}
		}
		sort.Slice(subDirs, func(i, j int) bool { return subDirs[i].path < subDirs[j].path })
		queue = append(queue, subDirs...)
	}

	if m.deps.DB != nil && len(cacheBatch) > 0 {
		_ = m.deps.DB.UpsertCloudFileCacheBatch(ctx, cacheBatch)
	}
	return out, nil
}

func (m *u115DirectoryMonitor) recognizeU115Candidate(ctx context.Context, cand u115VideoCandidate) (*domain.ParsedMedia, *domain.MediaInfo, error) {
	dirChain := buildDirChainUnderMonitorRoot(cand.Path, cand.ScanRoot)
	var (
		parsed  *domain.ParsedMedia
		media   *domain.MediaInfo
		metaErr error
	)
	if m.deps.MediaChain != nil {
		parsed, media, metaErr = m.deps.MediaChain.Recognize(ctx, cand.Name, "", dirChain, true)
	} else if m.deps.Recognizer != nil {
		parsed, _ = m.deps.Recognizer.Parse(ctx, cand.Name, "", dirChain, true)
	}
	if parsed == nil {
		parsed = metainfo.ParsePath(cand.Path)
	}
	if parsed == nil {
		return nil, nil, metaErr
	}
	if !media.HasValidExternalMetadata() {
		return parsed, nil, metaErr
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

	remapInvoker := m.deps.EpisodeRemapHooks
	if remapInvoker == nil && m.deps.TransferChain != nil {
		remapInvoker = m.deps.TransferChain.EpisodeRemapHook()
	}
	if remapInvoker != nil {
		parsed, _ = chain.ApplyTransferEpisodeRemap(
			ctx,
			remapInvoker,
			cand.Path,
			"",
			parsed,
			media,
			0,
			nil,
			strings.TrimSpace(parsed.EpisodeGroup),
		)
	}
	return parsed, media, nil
}

func (m *u115DirectoryMonitor) buildTargetRelPath(
	ctx context.Context,
	parsed *domain.ParsedMedia,
	media *domain.MediaInfo,
	cand u115VideoCandidate,
	pol resolvedDirectoryPolicy,
) (domain.MediaRelPath, error) {
	if pol.Renaming {
		return buildStandardMediaRelPathForRootWithMeta(
			ctx,
			m.deps.DB,
			m.deps.CategoryMatcher,
			m.deps.MediaChain,
			parsed,
			media,
			cand.Path,
			pol.DestRoot,
			pol.HasFolderFlags,
			pol.UseTypeFolder,
			pol.UseCatFolder,
			m.deps.RenameHooks,
		)
	}
	var prefixes []string
	if pol.UseTypeFolder && media != nil {
		switch media.Type {
		case domain.MediaTypeMovie:
			prefixes = append(prefixes, "电影")
		case domain.MediaTypeTV:
			prefixes = append(prefixes, "电视剧")
		}
	}
	if pol.UseCatFolder && media != nil && strings.TrimSpace(media.Category) != "" {
		_, catSegs, cerr := domain.ValidateCategoryPath(media.Category)
		if cerr != nil {
			return "", cerr
		}
		prefixes = append(prefixes, catSegs...)
	}
	sourceRoot := strings.TrimSpace(pol.SourceRoot)
	if sourceRoot == "" {
		sourceRoot = strings.TrimSpace(cand.ScanRoot)
	}
	relUnderSrc := resolveNonRenamingRelPath(cand.Path, sourceRoot, true)
	if relUnderSrc == "" {
		relUnderSrc = cand.Name
	}
	return domain.NewMediaRelPath(domain.AssembleLibraryRelPath(pol.DestRoot, prefixes, relUnderSrc))
}

func (m *u115DirectoryMonitor) collectCloudCompanions(
	ctx context.Context,
	cand u115VideoCandidate,
	targetMainBase string,
	preloadedDirEntries map[string][]cloud115.FileItem,
) []chain.CompanionFile {
	siblings := preloadedDirEntries[cand.ParentDir]
	if len(siblings) == 0 && m.deps.DB != nil && cand.ParentCID != "" {
		if children, err := m.deps.DB.ListCloudFileCacheChildren(ctx, "u115", cand.ParentCID); err == nil && len(children) > 0 {
			siblings = make([]cloud115.FileItem, 0, len(children))
			for _, ch := range children {
				cp := normalizeU115CloudMonitorPath(ch.CloudPath)
				if cp == "" {
					continue
				}
				siblings = append(siblings, cloud115.FileItem{
					Storage: "u115",
					FileID:  strings.TrimSpace(ch.RemoteFileID),
					Name:    path.Base(cp),
					Path:    cp,
					IsDir:   ch.IsDir,
				})
			}
			preloadedDirEntries[cand.ParentDir] = siblings
		}
	}
	if len(siblings) == 0 {
		return nil
	}
	return matchOfflineCloudCompanions(offlineVideoCandidate{
		FileID:    cand.FileID,
		PickCode:  cand.PickCode,
		Path:      cand.Path,
		Name:      cand.Name,
		Size:      cand.Size,
		ParentDir: cand.ParentDir,
	}, targetMainBase, siblings)
}

type u115MonitorTickResult struct {
	HasRules bool
	Stats    u115MonitorFlushStats
}

// mergeU115MonitorWatchRoots 将 115 目录监控的有效来源目录合并进 treeSync 的 WatchRoots（不破坏已有 STRM 映射根），
// 确保整文件夹转存到监控目录时 TreeSynchronizer 可自动展开子树，且未开启 STRM 自动同步时也能按需巡检。
func mergeU115MonitorWatchRoots(ctx context.Context, database *db.DB, treeSync *cloud115.TreeSynchronizer, plan u115MonitorScanPlan) {
	if treeSync == nil || len(plan.WatchRoots) == 0 {
		return
	}
	existing := treeSync.WatchRoots()
	seen := make(map[string]struct{}, len(existing)+len(plan.WatchRoots))
	out := make([]cloud115.WatchRoot, 0, len(existing)+len(plan.WatchRoots))
	for _, r := range existing {
		norm := normalizeU115CloudMonitorPath(r.CloudPath)
		if norm == "" {
			continue
		}
		key := strings.ToLower(norm)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, r)
	}
	changed := false
	for _, dir := range plan.WatchRoots {
		norm := normalizeU115CloudMonitorPath(dir)
		if norm == "" || norm == "/" {
			continue
		}
		key := strings.ToLower(norm)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		cid := ""
		if database != nil {
			for _, cand := range []string{norm, norm + "/"} {
				if r, err := database.GetCloudFileCacheByPath(ctx, "u115", cand); err == nil && r != nil && r.IsDir {
					if fid := strings.TrimSpace(r.RemoteFileID); fid != "" && fid != "0" {
						cid = fid
					}
					break
				}
			}
		}
		out = append(out, cloud115.WatchRoot{
			CID:       cid,
			CloudPath: norm,
		})
		changed = true
	}
	if changed {
		treeSync.SetWatchRoots(out)
	}
}

// runU115DirectoryMonitorTick 在目录监控定时/手动任务中按需驱动 115 LifeEvent 增量拉取与待整理队列推进：
// - 未配置 115 监控规则或未配置 115 凭证时零 API 调用、零 WARN 静默跳过；
// - 即使未开启 STRM 自动同步，只要存在启用 115 目录监控规则即可按需拉取 LifeEvent；
// - 冷却期内跳过拉取并由 FlushDue 保留暂缓待整理项。
func runU115DirectoryMonitorTick(ctx context.Context, deps transferJobDeps, manual bool) (u115MonitorTickResult, error) {
	var res u115MonitorTickResult
	if deps.DB == nil || deps.TransferChain == nil {
		return res, nil
	}
	if !api.IsCloudSuiteEnabled(ctx, deps.DB) {
		return res, nil
	}

	plan := collectU115DirectoryMonitorScanPlan(ctx, deps.DB, deps.DefaultStrmRoot, deps.DefaultRedirectBaseURL)
	if len(plan.SkippedOverlaps) > 0 {
		if deps.U115Monitor != nil {
			deps.U115Monitor.logOverlapsThrottled(ctx, plan.SkippedOverlaps)
		} else if deps.Logger != nil {
			for _, ov := range plan.SkippedOverlaps {
				deps.Logger.WarnContext(ctx, "跳过与 115 媒体库路径重合或互为父子的云盘监控目录，严防自循环",
					"download_path", ov.DownloadPath,
					"library_root", ov.LibraryRoot,
				)
			}
		}
	}
	if len(plan.WatchRoots) == 0 {
		return res, nil
	}
	res.HasRules = true

	has115Creds, _ := check115AuditAvailability(ctx, deps.DB, deps.Cloud115)
	if has115Creds && deps.TreeSync != nil {
		mergeU115MonitorWatchRoots(ctx, deps.DB, deps.TreeSync, plan)
		cooling, _, _ := checkTransferCloudGuard(deps)
		has115OpenAPI := deps.Cloud115 != nil && deps.Cloud115.HasOpenAPIChannel() && !deps.Cloud115.IsOpenAPIDisabled()
		has115Cookie := deps.Cloud115 != nil && deps.Cloud115.HasCookieChannel()
		cookieInBackoff := deps.Cloud115 != nil && deps.Cloud115.IsCookieAuthInBackoff()
		skipBackoff := !manual && !has115OpenAPI && has115Cookie && cookieInBackoff

		if !cooling && !skipBackoff {
			var (
				syncRes *cloud115.SyncResult
				serr    error
			)
			if manual {
				syncRes, serr = deps.TreeSync.SyncIncrementalForce(ctx)
			} else {
				syncRes, serr = deps.TreeSync.SyncIncremental(ctx)
			}
			if serr == nil && syncRes != nil && len(syncRes.Changes) > 0 && deps.EventBus != nil {
				waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				_ = deps.EventBus.WaitIdle(waitCtx)
				cancel()
			}
		}
	}

	if deps.U115Monitor != nil {
		var (
			stats u115MonitorFlushStats
			ferr  error
		)
		if manual {
			stats, ferr = deps.U115Monitor.FlushNow(ctx)
		} else {
			stats, ferr = deps.U115Monitor.FlushDue(ctx)
		}
		res.Stats = stats
		if ferr != nil {
			return res, ferr
		}
	}
	return res, nil
}
