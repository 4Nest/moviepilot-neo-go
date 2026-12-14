package mediaserver

import (
	"context"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

// RefreshBatchFunc 在防抖窗口到期后一次性提交批量路径刷新。
type RefreshBatchFunc func(ctx context.Context, serverName string, paths []string) error

// RefreshUpdateBatchFunc 在防抖窗口到期后一次性提交带 UpdateType（Created/Modified/Deleted）的批量路径刷新。
type RefreshUpdateBatchFunc func(ctx context.Context, serverName string, updates []RefreshUpdate) error

const (
	defaultRefreshMaxBatchSize = 200
	bulkFileFoldThreshold      = 64
)

// RefreshDebouncer 实现 Emby / Jellyfin / Plex 路径防抖批量局部刷新：
// 同一媒体服务器在窗口期内的密集入库或删片路径自动去重、O(N log N) 父子路径收敛后按分片批量提交，
// 并受 maxWait 封顶约束，避免高频扫库风暴与持续写入饿死。
type RefreshDebouncer struct {
	window        time.Duration
	maxWait       time.Duration
	maxBatchSize  int
	onFlush       RefreshBatchFunc
	onFlushUpdate RefreshUpdateBatchFunc

	mu          sync.Mutex
	pending     map[string]map[string]string // serverName -> (path -> UpdateType)
	timers      map[string]*time.Timer
	firstAdded  map[string]time.Time
	timerTarget map[string]time.Time
	closed      bool
}

func newRefreshDebouncerBase(window time.Duration, onFlush RefreshBatchFunc, onFlushUpdate RefreshUpdateBatchFunc) *RefreshDebouncer {
	if window <= 0 {
		window = DefaultRefreshDebounce
	}
	maxWait := window * 3
	if maxWait < window {
		maxWait = window
	}
	return &RefreshDebouncer{
		window:        window,
		maxWait:       maxWait,
		maxBatchSize:  defaultRefreshMaxBatchSize,
		onFlush:       onFlush,
		onFlushUpdate: onFlushUpdate,
		pending:       make(map[string]map[string]string),
		timers:        make(map[string]*time.Timer),
		firstAdded:    make(map[string]time.Time),
		timerTarget:   make(map[string]time.Time),
	}
}

func NewRefreshDebouncer(window time.Duration, onFlush RefreshBatchFunc) *RefreshDebouncer {
	return newRefreshDebouncerBase(window, onFlush, nil)
}

// NewRefreshUpdateDebouncer 创建支持区分 Created/Modified/Deleted 语义的防抖刷新器。
func NewRefreshUpdateDebouncer(window time.Duration, onFlushUpdate RefreshUpdateBatchFunc) *RefreshDebouncer {
	return newRefreshDebouncerBase(window, nil, onFlushUpdate)
}

// SetMaxWait 设置最大等待封顶时长（防止持续写入导致防抖计时器被无限重置饿死）。
func (d *RefreshDebouncer) SetMaxWait(maxWait time.Duration) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.maxWait = maxWait
	d.mu.Unlock()
}

// SetMaxBatchSize 设置单次 flush 提交的最大路径分片大小。
func (d *RefreshDebouncer) SetMaxBatchSize(size int) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.maxBatchSize = size
	d.mu.Unlock()
}

// Add 将待刷新路径（默认 Created）加入指定服务器的防抖队列并重置/启动窗口计时器（受 maxWait 封顶约束）。
func (d *RefreshDebouncer) Add(serverName, targetPath string) {
	d.AddWithType(serverName, targetPath, "Created")
}

// AddWithType 将带 UpdateType（Created/Modified/Deleted）的待刷新路径加入防抖队列（受 maxWait 封顶约束）。
func (d *RefreshDebouncer) AddWithType(serverName, targetPath, updateType string) {
	p := normalizePosixPath(targetPath)
	if serverName == "" || p == "" {
		return
	}
	ut := strings.TrimSpace(updateType)
	if ut == "" {
		ut = "Created"
	}
	now := time.Now()

	var flushNow map[string]string
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	if d.pending[serverName] == nil {
		d.pending[serverName] = make(map[string]string)
		d.firstAdded[serverName] = now
	}
	if prev, exists := d.pending[serverName][p]; exists && prev != ut {
		// 同一防抖窗口内既有删除又有新增（如覆写/替旧同路径），收敛为 Modified 触发目录校验
		d.pending[serverName][p] = "Modified"
	} else {
		d.pending[serverName][p] = ut
	}

	nextTarget := now.Add(d.window)
	deadline := time.Time{}
	if d.maxWait > 0 {
		deadline = d.firstAdded[serverName].Add(d.maxWait)
		if nextTarget.After(deadline) {
			nextTarget = deadline
		}
	}

	if old := d.timers[serverName]; old != nil {
		if !deadline.IsZero() && !nextTarget.After(now) {
			// 已达到 maxWait 封顶，立刻摘出当前批次异步提交，绝不被高频 Add 持续推迟
			flushNow = d.pending[serverName]
			delete(d.pending, serverName)
			old.Stop()
			delete(d.timers, serverName)
			delete(d.firstAdded, serverName)
			delete(d.timerTarget, serverName)
			d.mu.Unlock()
			srv := serverName
			go func() {
				_ = d.flushPathMapWithDefaultTimeout(srv, flushNow)
			}()
			return
		}
		if !deadline.IsZero() && d.timerTarget[serverName].Equal(deadline) {
			// 计时器已封顶在 maxWait 截止时刻，无需再重置
			d.mu.Unlock()
			return
		}
		delay := nextTarget.Sub(now)
		if delay < time.Millisecond {
			delay = time.Millisecond
		}
		old.Reset(delay)
		d.timerTarget[serverName] = nextTarget
		d.mu.Unlock()
		return
	}

	delay := nextTarget.Sub(now)
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	srv := serverName
	d.timerTarget[srv] = nextTarget
	d.timers[srv] = time.AfterFunc(delay, func() {
		_ = d.flushServerAuto(srv)
	})
	d.mu.Unlock()
}

func (d *RefreshDebouncer) flushServerAuto(serverName string) error {
	d.mu.Lock()
	pathMap := d.pending[serverName]
	delete(d.pending, serverName)
	if t := d.timers[serverName]; t != nil {
		t.Stop()
		delete(d.timers, serverName)
	}
	delete(d.firstAdded, serverName)
	delete(d.timerTarget, serverName)
	d.mu.Unlock()
	return d.flushPathMapWithDefaultTimeout(serverName, pathMap)
}

func (d *RefreshDebouncer) flushPathMapWithDefaultTimeout(serverName string, pathMap map[string]string) error {
	if len(pathMap) == 0 || (d.onFlush == nil && d.onFlushUpdate == nil) {
		return nil
	}
	updates := compactRefreshUpdates(pathMap)
	return d.dispatchUpdateChunks(context.Background(), serverName, updates, true)
}

// FlushServer 立刻排空并批量提交指定服务器的全部挂起刷新路径。
func (d *RefreshDebouncer) FlushServer(ctx context.Context, serverName string) error {
	d.mu.Lock()
	pathMap := d.pending[serverName]
	delete(d.pending, serverName)
	if t := d.timers[serverName]; t != nil {
		t.Stop()
		delete(d.timers, serverName)
	}
	delete(d.firstAdded, serverName)
	delete(d.timerTarget, serverName)
	d.mu.Unlock()

	if len(pathMap) == 0 || (d.onFlush == nil && d.onFlushUpdate == nil) {
		return nil
	}
	updates := compactRefreshUpdates(pathMap)
	return d.dispatchUpdateChunks(ctx, serverName, updates, false)
}

func (d *RefreshDebouncer) dispatchUpdateChunks(ctx context.Context, serverName string, updates []RefreshUpdate, perChunkTimeout bool) error {
	if len(updates) == 0 || (d.onFlush == nil && d.onFlushUpdate == nil) {
		return nil
	}
	d.mu.Lock()
	chunkSize := d.maxBatchSize
	d.mu.Unlock()

	call := func(chunk []RefreshUpdate) error {
		runCtx := ctx
		var cancel context.CancelFunc
		if perChunkTimeout {
			runCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
		}
		if d.onFlushUpdate != nil {
			return d.onFlushUpdate(runCtx, serverName, chunk)
		}
		paths := make([]string, 0, len(chunk))
		for _, u := range chunk {
			paths = append(paths, u.Path)
		}
		return d.onFlush(runCtx, serverName, paths)
	}

	if chunkSize <= 0 || len(updates) <= chunkSize {
		return call(updates)
	}
	var firstErr error
	for start := 0; start < len(updates); start += chunkSize {
		end := start + chunkSize
		if end > len(updates) {
			end = len(updates)
		}
		if err := call(updates[start:end]); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// FlushAll 排空所有服务器的待刷新批次（供优雅停机调用）。
func (d *RefreshDebouncer) FlushAll(ctx context.Context) error {
	d.mu.Lock()
	servers := make([]string, 0, len(d.pending))
	for s := range d.pending {
		servers = append(servers, s)
	}
	d.mu.Unlock()

	var firstErr error
	for _, s := range servers {
		if err := d.FlushServer(ctx, s); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Close 停止新防抖计时并排空残留刷新批次。
func (d *RefreshDebouncer) Close(ctx context.Context) error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	return d.FlushAll(ctx)
}

// comparePathSlashFirst 按 '/' 优先于所有其他字符的字典序比较两条 POSIX 路径，
// 保证任意目录 p 的全部后代路径 p/... 严格紧邻 p 之后排列，便于单遍 O(N) 前缀收敛。
func comparePathSlashFirst(a, b string) bool {
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	for i := 0; i < minLen; i++ {
		ca, cb := a[i], b[i]
		if ca == cb {
			continue
		}
		if ca == '/' {
			return true
		}
		if cb == '/' {
			return false
		}
		return ca < cb
	}
	return len(a) < len(b)
}

func isDirAncestorOf(dir, cand string) bool {
	if dir == "" {
		return false
	}
	if dir == "/" {
		return strings.HasPrefix(cand, "/")
	}
	return cand == dir || (len(cand) > len(dir) && cand[len(dir)] == '/' && strings.HasPrefix(cand, dir))
}

// compactRefreshUpdates 对同批次路径做 O(N log N) 去重与父目录前缀收敛：
// - 大批量扫盘（>64 条）先将带扩展名的文件路径折叠至父目录，避免数万条 .strm 文件零折叠轰炸媒体服务器；
// - 再按 '/' 优先序排序单遍折叠被已存在无扩展名目录覆盖的子路径，保留 UpdateType（多态收敛为 Modified）。
func compactRefreshUpdates(set map[string]string) []RefreshUpdate {
	if len(set) == 0 {
		return nil
	}
	src := set
	if len(set) > bulkFileFoldThreshold {
		folded := make(map[string]string, len(set)/4+1)
		mergeKey := func(dstPath, ut string) {
			if ut == "" {
				ut = "Created"
			}
			if prev, exists := folded[dstPath]; exists && prev != ut {
				folded[dstPath] = "Modified"
			} else {
				folded[dstPath] = ut
			}
		}
		for p, ut := range set {
			if path.Ext(path.Base(p)) != "" {
				dir := path.Dir(p)
				if dir != "" && dir != "." {
					mergeKey(dir, ut)
					continue
				}
			}
			mergeKey(p, ut)
		}
		src = folded
	}

	list := make([]string, 0, len(src))
	for p := range src {
		list = append(list, p)
	}
	sort.Slice(list, func(i, j int) bool {
		return comparePathSlashFirst(list[i], list[j])
	})

	out := make([]RefreshUpdate, 0, len(list))
	lastDir := ""
	for _, cand := range list {
		if lastDir != "" && isDirAncestorOf(lastDir, cand) {
			continue
		}
		ut := src[cand]
		if ut == "" {
			ut = "Created"
		}
		out = append(out, RefreshUpdate{Path: cand, UpdateType: ut})
		if cand == "/" || path.Ext(path.Base(cand)) == "" {
			lastDir = cand
		}
	}
	return out
}

// compactRefreshPaths 兼容纯路径集合的 O(N log N) 前缀收敛辅助函数。
func compactRefreshPaths(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	m := make(map[string]string, len(set))
	for p := range set {
		m[p] = "Created"
	}
	updates := compactRefreshUpdates(m)
	out := make([]string, 0, len(updates))
	for _, u := range updates {
		out = append(out, u.Path)
	}
	return out
}
