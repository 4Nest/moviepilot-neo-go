package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestMediaServerDebounceRefreshAndWebhookDeleteLogging(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer embySrv.Close()

	mgr := NewManager(30*time.Millisecond, nil)
	mgr.SetLogger(logMgr.Logger(domain.ScopeMediaServer))
	if _, err := mgr.Register(ServerConfig{Name: "Emby-Main", Type: ServerTypeEmby, Host: embySrv.URL, APIKey: "secret_emby_key", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	ctx := logging.WithTraceID(context.Background(), "trace-ms-001")
	_ = mgr.ScheduleRefresh(ctx, "Emby-Main", "/media/TV/Show/S01/E01.mkv", domain.MediaTypeTV)
	_ = mgr.ScheduleRefresh(ctx, "Emby-Main", "/media/TV/Show/S01/E02.mkv", domain.MediaTypeTV)
	if err := mgr.FlushRefreshes(ctx); err != nil {
		t.Fatal(err)
	}

	proc := &WebhookProcessor{
		DeleteConfirmEnabled: true,
		ConfirmStore:         NewMemoryDeleteConfirmStore(),
		Logger:               logMgr.Logger(domain.ScopeMediaServer),
	}
	// 1. 有效非删片 Webhook 事件（如 library.new）应输出 INFO
	if _, err := proc.HandleWebhook(ctx, &WebhookEvent{
		Channel:    ServerTypeEmby,
		ServerName: "Emby-Main",
		Event:      "library.new",
		ItemName:   "新入库电影",
		ItemPath:   "/media/Movies/New.mkv",
	}); err != nil {
		t.Fatalf("HandleWebhook library.new 失败: %v", err)
	}
	// 2. Emby 虚拟占位条目删片事件应保持 DEBUG 静默，不刷 INFO
	if _, err := proc.HandleWebhook(ctx, &WebhookEvent{
		Channel:    ServerTypeEmby,
		ServerName: "Emby-Main",
		Event:      "library.deleted",
		ItemName:   "虚拟占位剧集",
		ItemPath:   "/strm/TV/Virtual.strm",
		Raw:        map[string]any{"item_isvirtual": true},
	}); err != nil {
		t.Fatalf("HandleWebhook virtual delete 失败: %v", err)
	}
	// 3. 真实删片事件进入待确认并二次审批
	rec, err := proc.HandleWebhook(ctx, &WebhookEvent{
		Channel:    ServerTypeEmby,
		ServerName: "Emby-Main",
		Event:      "library.deleted",
		ItemName:   "Test Movie",
		ItemPath:   "/strm/Movies/Test.strm",
	})
	if err != nil || rec == nil {
		t.Fatalf("HandleWebhook 失败: %v", err)
	}
	if _, err := proc.ApproveDelete(ctx, rec.ID, true); err != nil {
		t.Fatal(err)
	}

	res, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeMediaServer, Limit: 30})
	var hasRefresh, hasNewEventInfo, hasDeleteQueue, hasApprove bool
	for _, it := range res.Items {
		if strings.Contains(it.Message, "secret_emby_key") {
			t.Fatalf("泄露 Emby APIKey: %+v", it)
		}
		if strings.Contains(it.Message, "虚拟占位剧集") {
			t.Fatalf("虚拟占位条目删片事件不应在默认 INFO 级别刷屏: %+v", it)
		}
		if it.Level == "INFO" && strings.Contains(it.Message, "防抖局部刷新完成（合并 2 条路径）") {
			hasRefresh = true
		}
		if it.Level == "INFO" && strings.Contains(it.Message, "Webhook 事件：library.new") &&
			it.Fields["path"] == "/media/Movies/New.mkv" && it.Fields["title"] == "新入库电影" {
			hasNewEventInfo = true
		}
		if it.Level == "INFO" && strings.Contains(it.Message, "同步删除待确认") {
			hasDeleteQueue = true
		}
		if it.Level == "INFO" && strings.Contains(it.Message, "删片二次审批已执行") {
			hasApprove = true
		}
	}
	if !hasRefresh || !hasNewEventInfo || !hasDeleteQueue || !hasApprove {
		t.Fatalf("mediaserver 日志覆盖不足: refresh=%v newEvent=%v queue=%v approve=%v items=%+v",
			hasRefresh, hasNewEventInfo, hasDeleteQueue, hasApprove, res.Items)
	}
}

func TestEmbyUnmatchedRefreshPathLogsWarning(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users":
			_, _ = w.Write([]byte(`[{"Id":"u1","Name":"admin","Policy":{"IsAdministrator":true}}]`))
		case "/emby/Users/u1/Views":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"lib1","Name":"电影","Type":"CollectionFolder","CollectionType":"movies"}]}`))
		case "/emby/Library/VirtualFolders/Query":
			_, _ = w.Write([]byte(`{"Items":[{"ItemId":"lib1","Name":"电影","Locations":["/media/strm/Movie"]}]}`))
		case "/emby/Library/Media/Updated":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	mgr := NewManager(20*time.Millisecond, nil)
	mgr.SetLogger(logMgr.Logger(domain.ScopeMediaServer))
	if _, err := mgr.Register(ServerConfig{Name: "Emby", Type: ServerTypeEmby, Host: embySrv.URL, APIKey: "k", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	// 1. 落在 /media/strm/电影/...（未命中 Emby 的 /media/strm/Movie）应输出 WARN 明确提示路径未匹配
	_ = mgr.ScheduleRefresh(context.Background(), "Emby", "/media/strm/电影/外语电影/泥面人.strm", domain.MediaTypeMovie)
	if err := mgr.FlushRefreshes(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 2. 落在 /media/strm/Movie/... 应输出 INFO 且标明命中媒体库「电影」
	_ = mgr.ScheduleRefresh(context.Background(), "Emby", "/media/strm/Movie/外语电影/泥面人.strm", domain.MediaTypeMovie)
	if err := mgr.FlushRefreshes(context.Background()); err != nil {
		t.Fatal(err)
	}

	res, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeMediaServer, Limit: 20})
	var sawWarn, sawMatchedInfo bool
	for _, it := range res.Items {
		if it.Level == "WARN" && strings.Contains(it.Message, "未落入任何已配置媒体库根目录") {
			sawWarn = true
		}
		if it.Level == "INFO" && strings.Contains(it.Message, "命中媒体库：电影") {
			sawMatchedInfo = true
		}
	}
	if !sawWarn || !sawMatchedInfo {
		t.Fatalf("期望同时检出未匹配 WARN 与命中媒体库 INFO: warn=%v matched=%v items=%+v", sawWarn, sawMatchedInfo, res.Items)
	}
}

func TestEmbyScheduleDeleteRefreshSendsDeletedUpdateType(t *testing.T) {
	var (
		mu       sync.Mutex
		received []RefreshUpdate
	)
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Library/Media/Updated":
			var body struct {
				Updates []RefreshUpdate `json:"Updates"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("解析 Emby 更新载荷失败: %v", err)
			}
			mu.Lock()
			received = append(received, body.Updates...)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	mgr := NewManager(20*time.Millisecond, nil)
	defer mgr.Close(context.Background())
	if _, err := mgr.Register(ServerConfig{Name: "Emby", Type: ServerTypeEmby, Host: embySrv.URL, APIKey: "k", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	_ = mgr.ScheduleDeleteRefresh(ctx, "Emby", "/media/strm/Movie/外语电影/泥面人 (2026)/old-AMZN.strm", domain.MediaTypeMovie)
	_ = mgr.ScheduleRefresh(ctx, "Emby", "/media/strm/Movie/外语电影/泥面人 (2026)/new-MA.strm", domain.MediaTypeMovie)
	// 同一路径在同窗口内先删后建应收敛为 Modified
	_ = mgr.ScheduleDeleteRefresh(ctx, "Emby", "/media/strm/Movie/外语电影/泥面人 (2026)/same.strm", domain.MediaTypeMovie)
	_ = mgr.ScheduleRefresh(ctx, "Emby", "/media/strm/Movie/外语电影/泥面人 (2026)/same.strm", domain.MediaTypeMovie)

	if err := mgr.FlushRefreshes(ctx); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	got := make(map[string]string, len(received))
	for _, u := range received {
		got[u.Path] = u.UpdateType
	}
	if got["/media/strm/Movie/外语电影/泥面人 (2026)/old-AMZN.strm"] != "Deleted" {
		t.Fatalf("删片路径期望 UpdateType=Deleted，实际 got=%+v", got)
	}
	if got["/media/strm/Movie/外语电影/泥面人 (2026)/new-MA.strm"] != "Created" {
		t.Fatalf("入库路径期望 UpdateType=Created，实际 got=%+v", got)
	}
	if got["/media/strm/Movie/外语电影/泥面人 (2026)/same.strm"] != "Modified" {
		t.Fatalf("同窗口删+建同路径期望 UpdateType=Modified，实际 got=%+v", got)
	}
}
