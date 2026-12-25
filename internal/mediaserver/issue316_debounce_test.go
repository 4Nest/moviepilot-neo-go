package mediaserver

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestIssue316_ManagerSetDebounceHotReload(t *testing.T) {
	var flushCount atomic.Int32
	flushedCh := make(chan []string, 2)

	d := NewRefreshDebouncer(10*time.Second, func(_ context.Context, _ string, paths []string) error {
		flushCount.Add(1)
		flushedCh <- append([]string(nil), paths...)
		return nil
	})
	defer d.Close(context.Background())

	if got := d.Window(); got != 10*time.Second {
		t.Fatalf("初始窗口应为 10s，实际=%v", got)
	}

	// 热更新为 30ms 后新入队路径应按新窗口快速刷盘
	d.SetWindow(30 * time.Millisecond)
	if got := d.Window(); got != 30*time.Millisecond {
		t.Fatalf("热更新后窗口应为 30ms，实际=%v", got)
	}
	d.Add("emby-main", "/media/movies/A (2024)/A.mkv")

	select {
	case paths := <-flushedCh:
		if len(paths) != 1 || paths[0] != "/media/movies/A (2024)/A.mkv" {
			t.Fatalf("刷盘路径异常: %v", paths)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("热更新防抖窗口至 30ms 后未按期刷盘")
	}

	// Manager 级 SetDebounce / DebounceWindow 透传验证（非正值回退默认 3s）
	mgr := NewManager(15*time.Second, nil)
	defer mgr.Close(context.Background())
	if got := mgr.DebounceWindow(); got != 15*time.Second {
		t.Fatalf("Manager 初始防抖窗口应为 15s，实际=%v", got)
	}
	mgr.SetDebounce(45 * time.Second)
	if got := mgr.DebounceWindow(); got != 45*time.Second {
		t.Fatalf("Manager 热更新防抖窗口应为 45s，实际=%v", got)
	}
	mgr.SetDebounce(0)
	if got := mgr.DebounceWindow(); got != DefaultRefreshDebounce {
		t.Fatalf("Manager 传入 0 时应回退 DefaultRefreshDebounce(%v)，实际=%v", DefaultRefreshDebounce, got)
	}
}
