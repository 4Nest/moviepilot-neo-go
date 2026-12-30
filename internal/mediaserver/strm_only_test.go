package mediaserver

import (
	"context"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestListAutomationClientsSkipsStrmOnly(t *testing.T) {
	mgr := NewManager(0, nil)
	if _, err := mgr.Register(ServerConfig{Name: "Emby", Type: ServerTypeEmby, Host: "http://127.0.0.1:8096", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Register(ServerConfig{Name: "PornEmby", Type: ServerTypeEmby, Host: "http://127.0.0.1:8099", Enabled: true, StrmOnly: true}); err != nil {
		t.Fatal(err)
	}
	if got := len(mgr.ListClients()); got != 2 {
		t.Fatalf("ListClients 应包含全部实例，got=%d", got)
	}
	clients := mgr.ListAutomationClients()
	if len(clients) != 1 || clients[0].Config().Name != "Emby" {
		t.Fatalf("ListAutomationClients 应排除 strm_only，got=%+v", clients)
	}
}

func TestBroadcastRefreshSkipsStrmOnlyButExplicitServerAllowed(t *testing.T) {
	mgr := NewManager(time.Hour, nil)
	if _, err := mgr.Register(ServerConfig{Name: "Emby", Type: ServerTypeEmby, Host: "http://127.0.0.1:8096", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Register(ServerConfig{Name: "PornEmby", Type: ServerTypeEmby, Host: "http://127.0.0.1:8099", Enabled: true, StrmOnly: true}); err != nil {
		t.Fatal(err)
	}

	if err := mgr.ScheduleRefresh(context.Background(), "", "/downloads6/strm/电影/a.strm", domain.MediaTypeMovie); err != nil {
		t.Fatal(err)
	}
	mgr.debouncer.mu.Lock()
	_, hasEmby := mgr.debouncer.pending["Emby"]
	_, hasPorn := mgr.debouncer.pending["PornEmby"]
	mgr.debouncer.mu.Unlock()
	if !hasEmby || hasPorn {
		t.Fatalf("广播刷新应包含普通实例且跳过 strm_only：hasEmby=%v hasPorn=%v", hasEmby, hasPorn)
	}

	if err := mgr.ScheduleRefresh(context.Background(), "PornEmby", "/downloads6/strmav/日本AV/b.strm", domain.MediaTypeMovie); err != nil {
		t.Fatal(err)
	}
	mgr.debouncer.mu.Lock()
	_, hasPorn = mgr.debouncer.pending["PornEmby"]
	mgr.debouncer.mu.Unlock()
	if !hasPorn {
		t.Fatalf("显式 server_name 仍应能调度 strm_only 实例刷新")
	}
}

func TestFindMediaPresenceSkipsStrmOnlyServers(t *testing.T) {
	mgr := NewManager(0, nil)
	if _, err := mgr.Register(ServerConfig{Name: "PornEmby", Type: ServerTypeEmby, Host: "http://127.0.0.1:1", Enabled: true, StrmOnly: true}); err != nil {
		t.Fatal(err)
	}
	pres := mgr.FindMediaPresence(context.Background(), domain.MediaTypeTV, 12345, "", "Demo", "2025")
	if pres.QueriedAny {
		t.Fatalf("strm_only 实例不应进入 FindMediaPresence 自动判重链路: %+v", pres)
	}
}

func TestWebhookProcessorIgnoreServerShortCircuits(t *testing.T) {
	proc := &WebhookProcessor{IgnoreServer: func(name string) bool { return name == "PornEmby" }}
	rec, err := proc.HandleWebhook(context.Background(), &WebhookEvent{ServerName: "PornEmby", Event: "library.new", ItemName: "x"})
	if err != nil || rec != nil {
		t.Fatalf("被忽略的 strm_only 服务器 webhook 应直接返回 nil, nil：rec=%v err=%v", rec, err)
	}
}
