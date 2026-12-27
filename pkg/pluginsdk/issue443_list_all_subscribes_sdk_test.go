package pluginsdk

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestIssue443_HostClientListSubscribesAndListAllSubscribes(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "mp-sdk-443-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "host.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	type capturedReq struct {
		Method   string
		Path     string
		RawQuery string
		HasInc   bool
		IncVal   string
		UserVal  string
	}
	var last capturedReq

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/subscribes", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		last = capturedReq{
			Method:   r.Method,
			Path:     r.URL.Path,
			RawQuery: r.URL.RawQuery,
			HasInc:   q.Has("include_inactive"),
			IncVal:   q.Get("include_inactive"),
			UserVal:  q.Get("username"),
		}
		if q.Get("include_inactive") == "true" {
			items := []SubscribeItem{
				{ID: 1, Name: "NewShow", State: "N", Username: "alice"},
				{ID: 2, Name: "RunShow", State: "R", Username: "alice"},
				{ID: 3, Name: "HoldShow", State: "H", Username: "bob"},
				{ID: 4, Name: "PausedShow", State: "S", Username: "alice"},
				{ID: 5, Name: "PendingShow", State: "P", Username: "bob"},
			}
			if u := q.Get("username"); u != "" {
				var filtered []SubscribeItem
				for _, it := range items {
					if it.Username == u {
						filtered = append(filtered, it)
					}
				}
				items = filtered
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}
		items := []SubscribeItem{
			{ID: 1, Name: "NewShow", State: "N", Username: "alice"},
			{ID: 2, Name: "RunShow", State: "R", Username: "alice"},
			{ID: 3, Name: "HoldShow", State: "H", Username: "bob"},
		}
		if u := q.Get("username"); u != "" {
			var filtered []SubscribeItem
			for _, it := range items {
				if it.Username == u {
					filtered = append(filtered, it)
				}
			}
			items = filtered
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cli := NewHostClient(sockPath, "test-token")
	ctx := context.Background()

	// 1. 旧方法 ListSubscribes(ctx, "") 不携带 include_inactive 参数
	active, err := cli.ListSubscribes(ctx, "")
	if err != nil {
		t.Fatalf("ListSubscribes(\"\") failed: %v", err)
	}
	if last.Method != http.MethodGet || last.Path != "/host/v1/subscribes" || last.HasInc || last.RawQuery != "" {
		t.Fatalf("ListSubscribes(\"\") 请求参数异常: %+v", last)
	}
	if len(active) != 3 {
		t.Fatalf("ListSubscribes(\"\") count=%d, want 3", len(active))
	}

	// 2. 旧方法 ListSubscribes(ctx, "alice") 仅携带 username，不携带 include_inactive
	aliceActive, err := cli.ListSubscribes(ctx, "alice")
	if err != nil {
		t.Fatalf("ListSubscribes(alice) failed: %v", err)
	}
	if last.HasInc || last.UserVal != "alice" {
		t.Fatalf("ListSubscribes(alice) 请求参数异常: %+v", last)
	}
	if len(aliceActive) != 2 {
		t.Fatalf("ListSubscribes(alice) count=%d, want 2", len(aliceActive))
	}

	// 3. 新方法 ListAllSubscribes(ctx, "") 携带 include_inactive=true 并解析 N/R/H/S/P
	all, err := cli.ListAllSubscribes(ctx, "")
	if err != nil {
		t.Fatalf("ListAllSubscribes(\"\") failed: %v", err)
	}
	if last.Method != http.MethodGet || last.Path != "/host/v1/subscribes" || !last.HasInc || last.IncVal != "true" || last.UserVal != "" {
		t.Fatalf("ListAllSubscribes(\"\") 请求参数异常: %+v", last)
	}
	gotStates := make([]string, 0, len(all))
	for _, it := range all {
		gotStates = append(gotStates, it.State)
	}
	if !slices.Equal(gotStates, []string{"N", "R", "H", "S", "P"}) {
		t.Fatalf("ListAllSubscribes(\"\") states=%v, want [N R H S P]", gotStates)
	}

	// 4. 新方法 ListAllSubscribes(ctx, "alice") 同时携带 include_inactive=true 与 username=alice
	aliceAll, err := cli.ListAllSubscribes(ctx, "alice")
	if err != nil {
		t.Fatalf("ListAllSubscribes(alice) failed: %v", err)
	}
	if !last.HasInc || last.IncVal != "true" || last.UserVal != "alice" {
		t.Fatalf("ListAllSubscribes(alice) 请求参数异常: %+v", last)
	}
	aliceStates := make([]string, 0, len(aliceAll))
	for _, it := range aliceAll {
		aliceStates = append(aliceStates, it.State)
	}
	if !slices.Equal(aliceStates, []string{"N", "R", "S"}) {
		t.Fatalf("ListAllSubscribes(alice) states=%v, want [N R S]", aliceStates)
	}
}
