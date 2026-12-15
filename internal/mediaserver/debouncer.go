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

// RefreshDebouncer 实现 Emby / Jellyfin 路径防抖批量局部刷新：
// 同一媒体服务器在窗口期内的密集入库或删片路径自动去重、父子路径收敛后单次批量提交，避免高频扫库风暴。
type RefreshDebouncer struct {
	window        time.Duration
	onFlush       RefreshBatchFunc
	onFlushUpdate RefreshUpdateBatchFunc

	mu      sync.Mutex
	pending map[string]map[string]string // serverName -> (path -> UpdateType)
	timers  map[string]*time.Timer
	closed  bool
}

func NewRefreshDebouncer(window time.Duration, onFlush RefreshBatchFunc) *RefreshDebouncer {
	if window <= 0 {
		window = DefaultRefreshDebounce
	}
	return &RefreshDebouncer{
		window:  window,
		onFlush: onFlush,
		pending: make(map[string]map[string]string),
		timers:  make(map[string]*time.Timer),
	}
}

// NewRefreshUpdateDebouncer 创建支持区分 Created/Modified/Deleted 语义的防抖刷新器。
func NewRefreshUpdateDebouncer(window time.Duration, onFlushUpdate RefreshUpdateBatchFunc) *RefreshDebouncer {
	if window <= 0 {
		window = DefaultRefreshDebounce
	}
	return &RefreshDebouncer{
		window:        window,
		onFlushUpdate: onFlushUpdate,
		pending:       make(map[string]map[string]string),
		timers:        make(map[string]*time.Timer),
	}
}

// Add 将待刷新路径（默认 Created）加入指定服务器的防抖队列并重置/启动窗口计时器。
func (d *RefreshDebouncer) Add(serverName, targetPath string) {
	d.AddWithType(serverName, targetPath, "Created")
}

// AddWithType 将带 UpdateType（Created/Modified/Deleted）的待刷新路径加入防抖队列。
func (d *RefreshDebouncer) AddWithType(serverName, targetPath, updateType string) {
	p := normalizePosixPath(targetPath)
	if serverName == "" || p == "" {
		return
	}
	ut := strings.TrimSpace(updateType)
	if ut == "" {
		ut = "Created"
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	if d.pending[serverName] == nil {
		d.pending[serverName] = make(map[string]string)
	}
	if prev, exists := d.pending[serverName][p]; exists && prev != ut {
		// 同一防抖窗口内既有删除又有新增（如覆写/替旧同路径），收敛为 Modified 触发目录校验
		d.pending[serverName][p] = "Modified"
	} else {
		d.pending[serverName][p] = ut
	}

	if old := d.timers[serverName]; old != nil {
		old.Reset(d.window)
		return
	}
	srv := serverName
	d.timers[srv] = time.AfterFunc(d.window, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = d.FlushServer(ctx, srv)
	})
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
	d.mu.Unlock()

	if len(pathMap) == 0 || (d.onFlush == nil && d.onFlushUpdate == nil) {
		return nil
	}
	updates := compactRefreshUpdates(pathMap)
	if d.onFlushUpdate != nil {
		return d.onFlushUpdate(ctx, serverName, updates)
	}
	paths := make([]string, 0, len(updates))
	for _, u := range updates {
		paths = append(paths, u.Path)
	}
	return d.onFlush(ctx, serverName, paths)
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

// compactRefreshUpdates 对同批次路径做去重和按目录收敛：如果某父目录已在批次中则折叠其子路径。
func compactRefreshUpdates(set map[string]string) []RefreshUpdate {
	list := make([]string, 0, len(set))
	for p := range set {
		list = append(list, p)
	}
	sort.Slice(list, func(i, j int) bool {
		if len(list[i]) != len(list[j]) {
			return len(list[i]) < len(list[j])
		}
		return list[i] < list[j]
	})

	var out []RefreshUpdate
	for _, cand := range list {
		covered := false
		for _, kept := range out {
			// 仅当 kept 是无扩展名的目录且为 cand 祖先时折叠
			if path.Ext(path.Base(kept.Path)) == "" && (cand == kept.Path || strings.HasPrefix(cand, kept.Path+"/")) {
				covered = true
				break
			}
		}
		if !covered {
			ut := set[cand]
			if ut == "" {
				ut = "Created"
			}
			out = append(out, RefreshUpdate{Path: cand, UpdateType: ut})
		}
	}
	return out
}
