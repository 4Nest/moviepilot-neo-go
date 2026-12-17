package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

func TestDashboardStatisticStaleWhileRevalidateDoesNotBlockOnSlowMediaServer(t *testing.T) {
	var slowMode atomic.Bool
	var userCount atomic.Int32
	userCount.Store(3)
	enteredSlow := make(chan struct{}, 1)

	embyMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/emby/Users" {
			if slowMode.Load() {
				select {
				case enteredSlow <- struct{}{}:
				default:
				}
				// 模拟媒体服务器离线/超时挂起
				select {
				case <-r.Context().Done():
					return
				case <-time.After(2 * time.Second):
				}
			}
			if userCount.Load() == 5 {
				_, _ = w.Write([]byte(`[{"Id":"1","Name":"u1"},{"Id":"2","Name":"u2"},{"Id":"3","Name":"u3"},{"Id":"4","Name":"u4"},{"Id":"5","Name":"u5"}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"Id":"1","Name":"u1"},{"Id":"2","Name":"u2"},{"Id":"3","Name":"u3"}]`))
			return
		}
		if r.URL.Path == "/emby/Items/Counts" {
			_, _ = w.Write([]byte(`{"MovieCount":10,"SeriesCount":20,"EpisodeCount":200}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer embyMock.Close()

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	defer func() { _ = msMgr.Close(context.Background()) }()
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "MainEmby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embyMock.URL,
		APIKey:  "k1",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "swr_stat.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()

	srv := NewServer(Dependencies{DB: database, MediaServer: msMgr})

	callHandler := func() map[string]any {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/statistic", nil)
		srv.handleDashboardStatistic(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d", rec.Code)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 1. 冷启动预热缓存 -> 拿到 3 用户与实时计数
	first := callHandler()
	if first["user_count"] != float64(3) || first["episode_count"] != float64(200) {
		t.Fatalf("冷启动返回异常: %+v", first)
	}

	// 2. 模拟缓存均已过期且 Emby 此时挂起超时 -> SWR 必须瞬时返回旧值（绝不卡 1.5s）
	slowMode.Store(true)
	srv.dashStatMu.Lock()
	srv.dashStatExpiry = time.Now().Add(-time.Second)
	srv.dashStatMu.Unlock()
	srv.dashMSCacheMu.Lock()
	srv.dashMSExpiry = time.Now().Add(-time.Second)
	srv.dashMSCacheMu.Unlock()

	start := time.Now()
	stale := callHandler()
	elapsed := time.Since(start)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("SWR 命中旧缓存时不应阻塞等待慢媒体服: elapsed=%v", elapsed)
	}
	if stale["user_count"] != float64(3) || stale["episode_count"] != float64(200) {
		t.Fatalf("SWR 返回旧值异常: %+v", stale)
	}

	// 确定性等待后台 SWR 协程进入慢速超时分支后，再恢复媒体服并等待刷新协程退出
	select {
	case <-enteredSlow:
	case <-time.After(2 * time.Second):
		t.Fatalf("等待 SWR 后台刷新进入慢媒体服分支超时")
	}
	slowMode.Store(false)
	userCount.Store(5)
	refreshFinished := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		srv.dashMSCacheMu.RLock()
		refreshing := srv.dashMSRefreshing
		srv.dashMSCacheMu.RUnlock()
		if !refreshing {
			refreshFinished = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !refreshFinished {
		t.Fatalf("等待 SWR 后台超时协程退出超时，dashMSRefreshing 仍为 true")
	}

	srv.dashStatMu.Lock()
	srv.dashStatExpiry = time.Now().Add(-time.Second)
	srv.dashStatMu.Unlock()
	srv.dashMSCacheMu.Lock()
	srv.dashMSExpiry = time.Now().Add(-time.Second)
	srv.dashMSCacheMu.Unlock()
	_ = callHandler() // 触发异步刷新

	var updated float64
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv.dashStatMu.Lock()
		srv.dashStatExpiry = time.Now().Add(-time.Second)
		srv.dashStatMu.Unlock()
		cur := callHandler()
		updated, _ = cur["user_count"].(float64)
		if updated == 5 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if updated != 5 {
		t.Fatalf("SWR 后台刷新后应更新 user_count=5，实际=%v", updated)
	}

	// 3. 当本地库已补齐完整 seasoninfo 后，即使旧 dashMSStat 曾缓存 200 集，也不得再覆盖本地精确集数
	srv.dashMSCacheMu.Lock()
	srv.dashMSStat = mediaserver.Statistic{MovieCount: 10, TVCount: 20, EpisodeCount: 200}
	srv.dashMSHasStat = true
	srv.dashMSStatFetched = true
	srv.dashMSHasResult = true
	srv.dashMSExpiry = time.Now().Add(time.Minute)
	srv.dashMSCacheMu.Unlock()
	st, hasLive, users := srv.resolveDashboardLiveMediaServer(context.Background(), false)
	if hasLive || st.EpisodeCount != 0 || users != 5 {
		t.Fatalf("needLiveCounts=false 时不应返回旧实时计数: st=%+v hasLive=%v users=%d", st, hasLive, users)
	}
}
