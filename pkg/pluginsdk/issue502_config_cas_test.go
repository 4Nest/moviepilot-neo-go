package pluginsdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func startIssue502MockConfigBridge(t *testing.T, handler http.Handler) *pluginsdk.HostClient {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "sdk502-*")
	if err != nil {
		t.Fatalf("create short socket dir failed: %v", err)
	}
	sockPath := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(sockDir)
		t.Fatalf("listen unix failed: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
		_ = os.RemoveAll(sockDir)
	})
	return pluginsdk.NewHostClient(sockPath, "tok-issue502-sdk")
}

func TestIssue502_HostClient_ConfigCASAndBackwardCompatibility(t *testing.T) {
	var (
		mu       sync.Mutex
		rev      uint64 = 1
		cfgStore        = map[string]any{"enabled": true, "mode": "initial"}
		putCalls atomic.Int32
	)

	client := startIssue502MockConfigBridge(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/host/v1/config" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			mu.Lock()
			curRev := rev
			cp := make(map[string]any, len(cfgStore))
			for k, v := range cfgStore {
				cp[k] = v
			}
			mu.Unlock()
			w.Header().Set(pluginsdk.HeaderETag, `"cfg-rev-`+strconv.FormatUint(curRev, 10)+`"`)
			w.Header().Set(pluginsdk.HeaderConfigRevision, strconv.FormatUint(curRev, 10))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cp)
		case http.MethodPut:
			putCalls.Add(1)
			var nextCfg map[string]any
			if err := json.NewDecoder(r.Body).Decode(&nextCfg); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			ifMatch := strings.TrimSpace(r.Header.Get(pluginsdk.HeaderIfMatch))
			mu.Lock()
			defer mu.Unlock()
			if ifMatch != "" {
				expectedRev := strconv.FormatUint(rev, 10)
				expectedETag := `"cfg-rev-` + expectedRev + `"`
				if ifMatch != expectedRev && ifMatch != expectedETag {
					w.Header().Set(pluginsdk.HeaderETag, expectedETag)
					w.Header().Set(pluginsdk.HeaderConfigRevision, expectedRev)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusPreconditionFailed)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"success":          false,
						"message":          "插件配置版本冲突，请重新读取最新配置后再保存",
						"current_revision": expectedRev,
						"etag":             expectedETag,
					})
					return
				}
			}
			cfgStore = nextCfg
			rev++
			newRevStr := strconv.FormatUint(rev, 10)
			w.Header().Set(pluginsdk.HeaderETag, `"cfg-rev-`+newRevStr+`"`)
			w.Header().Set(pluginsdk.HeaderConfigRevision, newRevStr)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pluginsdk.APIResponse{Success: true})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))

	ctx := context.Background()

	// 1. ConfigGetWithRevision 读取配置与当前 revision
	cfg, rev1, err := client.ConfigGetWithRevision(ctx)
	if err != nil {
		t.Fatalf("ConfigGetWithRevision 失败: %v", err)
	}
	if rev1 != "1" || cfg["mode"] != "initial" {
		t.Fatalf("ConfigGetWithRevision 返回异常: rev=%q cfg=%v", rev1, cfg)
	}

	// 2. 空或纯空白 ifMatch 必须在客户端直接拒绝，绝不发出 HTTP 请求或退化为无条件覆盖
	beforeCalls := putCalls.Load()
	for _, blank := range []string{"", "   ", "\t\n"} {
		if _, err := client.ConfigSaveIfMatch(ctx, map[string]any{"mode": "should-not-send"}, blank); err == nil {
			t.Fatalf("空白 ifMatch=%q 期望报错，实际返回 nil", blank)
		}
	}
	if putCalls.Load() != beforeCalls {
		t.Fatalf("空白 ifMatch 不应发起宿主请求，实际新增调用=%d", putCalls.Load()-beforeCalls)
	}

	// 3. ConfigSaveIfMatch 携带匹配 revision 成功递增
	cfg["mode"] = "cas-v2"
	rev2, err := client.ConfigSaveIfMatch(ctx, cfg, rev1)
	if err != nil {
		t.Fatalf("ConfigSaveIfMatch 失败: %v", err)
	}
	if rev2 != "2" {
		t.Fatalf("ConfigSaveIfMatch 期望新 revision=2，实际=%q", rev2)
	}

	// 4. 过期 revision 触发 HTTP 412 -> ErrConfigConflict + *ConfigConflictError（附带服务端最新 revision 与 ETag）
	_, err = client.ConfigSaveIfMatch(ctx, map[string]any{"mode": "stale-overwrite"}, rev1)
	if err == nil {
		t.Fatal("过期 revision 写入期望返回冲突错误，实际返回 nil")
	}
	if !errors.Is(err, pluginsdk.ErrConfigConflict) {
		t.Fatalf("期望 errors.Is(err, ErrConfigConflict) 为 true，实际 err=%v", err)
	}
	if !pluginsdk.IsConfigConflict(err) {
		t.Fatalf("期望 IsConfigConflict(err) 为 true，实际 err=%v", err)
	}
	if !pluginsdk.IsHostStatus(err, http.StatusPreconditionFailed) {
		t.Fatalf("期望 IsHostStatus(err, 412) 为 true，实际 err=%v", err)
	}
	var conflictErr *pluginsdk.ConfigConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("期望 errors.As 命中 *ConfigConflictError，实际=%T (%v)", err, err)
	}
	if conflictErr.CurrentRevision != "2" || conflictErr.CurrentETag != `"cfg-rev-2"` {
		t.Fatalf("冲突错误携带服务端版本不符: rev=%q etag=%q", conflictErr.CurrentRevision, conflictErr.CurrentETag)
	}

	// 5. 使用冲突错误返回的 CurrentETag 重试保存成功
	rev3, err := client.ConfigSaveIfMatch(ctx, map[string]any{"mode": "cas-v3"}, conflictErr.CurrentETag)
	if err != nil {
		t.Fatalf("使用 CurrentETag 重试 ConfigSaveIfMatch 失败: %v", err)
	}
	if rev3 != "3" {
		t.Fatalf("重试后期望 revision=3，实际=%q", rev3)
	}

	// 6. 既有 ConfigGet / ConfigSave 保持 100% 向后兼容（无条件覆盖）
	if err := client.ConfigSave(ctx, map[string]any{"mode": "legacy-unconditional"}); err != nil {
		t.Fatalf("ConfigSave 兼容调用失败: %v", err)
	}
	gotLegacy, err := client.ConfigGet(ctx)
	if err != nil {
		t.Fatalf("ConfigGet 兼容调用失败: %v", err)
	}
	if gotLegacy["mode"] != "legacy-unconditional" {
		t.Fatalf("ConfigGet 返回不符: %v", gotLegacy)
	}
}

func TestIssue502_HostClient_ConfigGetWithRevision_ETagFallback(t *testing.T) {
	client := startIssue502MockConfigBridge(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set(pluginsdk.HeaderETag, `"cfg-rev-7"`)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"k":"v"}`))
			return
		}
		if r.Header.Get(pluginsdk.HeaderIfMatch) != `"cfg-rev-7"` {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		w.Header().Set(pluginsdk.HeaderETag, `"cfg-rev-8"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))

	cfg, rev, err := client.ConfigGetWithRevision(context.Background())
	if err != nil {
		t.Fatalf("ConfigGetWithRevision 失败: %v", err)
	}
	if rev != `"cfg-rev-7"` || cfg["k"] != "v" {
		t.Fatalf("仅 ETag 响应头时应回退返回 ETag: rev=%q cfg=%v", rev, cfg)
	}
	nextRev, err := client.ConfigSaveIfMatch(context.Background(), map[string]any{"k": "v2"}, rev)
	if err != nil {
		t.Fatalf("ConfigSaveIfMatch 失败: %v", err)
	}
	if nextRev != `"cfg-rev-8"` {
		t.Fatalf("期望更新后回退返回新 ETag，实际=%q", nextRev)
	}
}
