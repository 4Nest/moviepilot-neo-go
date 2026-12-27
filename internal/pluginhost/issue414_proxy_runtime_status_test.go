package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type writeHeaderHookRecorder struct {
	*httptest.ResponseRecorder
	onWriteHeader func(statusCode int)
	hookCalled    bool
}

func (r *writeHeaderHookRecorder) WriteHeader(code int) {
	if !r.hookCalled && r.onWriteHeader != nil {
		r.hookCalled = true
		r.onWriteHeader(code)
	}
	r.ResponseRecorder.WriteHeader(code)
}

func TestServeProxy_RuntimeStatusSyncOnDirtyWrite(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	var (
		stateMu     sync.Mutex
		enabled     = false
		sidebarNav  = []pluginsdk.SidebarNavItem{}
		cronJobs    = []pluginsdk.CronJobSpec{}
		healthHits  atomic.Int32
		healthCtxOK atomic.Bool
	)

	var (
		lifecycleMu     sync.Mutex
		lifecycleEvents []string
	)
	mgr.SetLifecycleListener(func(pluginID, event string) {
		lifecycleMu.Lock()
		lifecycleEvents = append(lifecycleEvents, pluginID+":"+event)
		lifecycleMu.Unlock()
	})

	const (
		pluginID    = "IframeConfigDemo"
		pluginToken = "ephemeral-token-414"
	)

	mp := newManagedPlugin(filepath.Join(mgr.cfg.PluginsDir, pluginID), pluginsdk.Manifest{
		ID:               pluginID,
		Name:             "Iframe Config Demo",
		Version:          "1.0.0",
		StorageNamespace: pluginID,
		Permissions:      []string{pluginsdk.PermConfigRead, pluginsdk.PermConfigWrite},
		HTTPProxy: pluginsdk.HTTPProxySpec{
			Enabled: true,
		},
	})
	mp.grants = &PluginGrantRecord{
		PluginID: pluginID,
		Granted:  []string{pluginsdk.PermConfigRead, pluginsdk.PermConfigWrite},
	}

	bridgeHandler := mgr.buildHostBridgeHandler()
	callBridgeConfigSave := func(t *testing.T, payload map[string]any) {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal config payload 失败: %v", err)
		}
		req := httptest.NewRequest(http.MethodPut, "http://host/host/v1/config", bytes.NewReader(raw))
		req.Header.Set(pluginsdk.HeaderPluginToken, pluginToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		bridgeHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("宿主配置能力桥保存失败: code=%d body=%s", rec.Code, rec.Body.String())
		}
	}

	var cancelClientReq context.CancelFunc
	rt := &mockProxyRuntime{
		token: pluginToken,
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/_internal/health":
				healthHits.Add(1)
				_, hasDeadline := req.Context().Deadline()
				if req.Context().Err() == nil && hasDeadline {
					healthCtxOK.Store(true)
				}
				stateMu.Lock()
				respPayload := pluginsdk.HealthResponse{
					OK:         true,
					PluginID:   pluginID,
					Enabled:    enabled,
					SidebarNav: append([]pluginsdk.SidebarNavItem(nil), sidebarNav...),
					CronJobs:   append([]pluginsdk.CronJobSpec(nil), cronJobs...),
				}
				stateMu.Unlock()
				raw, _ := json.Marshal(respPayload)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(raw)),
					Request:    req,
				}, nil

			case "/_proxy/config":
				var reqCfg map[string]any
				_ = json.NewDecoder(req.Body).Decode(&reqCfg)
				callBridgeConfigSave(t, reqCfg)

				if failCode, ok := reqCfg["fail_status"].(float64); ok && failCode >= 400 {
					return &http.Response{
						StatusCode: int(failCode),
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"success":false,"message":"validation failed"}`)),
						Request:    req,
					}, nil
				}

				stateMu.Lock()
				if v, ok := reqCfg["enabled"].(bool); ok {
					enabled = v
				}
				if enabled {
					sidebarNav = []pluginsdk.SidebarNavItem{{
						NavKey:     "demo-panel",
						Title:      "Demo Panel",
						Section:    "automation",
						Permission: "admin",
					}}
					cronJobs = []pluginsdk.CronJobSpec{{
						ID:   "demo-sync",
						Name: "Demo Sync",
						Expr: "*/5 * * * *",
					}}
				} else {
					sidebarNav = []pluginsdk.SidebarNavItem{{
						NavKey:     "demo-panel-v2",
						Title:      "Demo Panel V2",
						Section:    "automation",
						Permission: "admin",
					}}
					cronJobs = []pluginsdk.CronJobSpec{{
						ID:   "demo-sync-v2",
						Name: "Demo Sync V2",
						Expr: "0 */2 * * *",
					}}
				}
				stateMu.Unlock()

				if cancelClientReq != nil {
					cancelClientReq()
					cancelClientReq = nil
				}

				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"success":true}`)),
					Request:    req,
				}, nil

			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
					Request:    req,
				}, nil
			}
		}),
	}

	mp.state = StateRunning
	mp.enabled = false
	mp.runtime = rt
	mgr.mu.Lock()
	mgr.plugins[pluginID] = mp
	mgr.namespaceOwners[normalizeNamespaceKey(pluginID)] = pluginID
	mgr.mu.Unlock()
	mgr.registerPluginToken(mp, pluginToken)

	actor := ProxyActor{Username: "admin", Role: "admin", IsSuperuser: true}

	// 1. 普通 GET / 非脏写请求不应额外调用 /_internal/health
	getRec := httptest.NewRecorder()
	mgr.ServeProxy(getRec, httptest.NewRequest(http.MethodGet, "/api/v1/plugin/proxy/"+pluginID+"/status", nil), pluginID, "/status", actor)
	if getRec.Code != http.StatusOK {
		t.Fatalf("普通 GET 代理失败: code=%d", getRec.Code)
	}
	cleanPostRec := httptest.NewRecorder()
	mgr.ServeProxy(cleanPostRec, httptest.NewRequest(http.MethodPost, "/api/v1/plugin/proxy/"+pluginID+"/ping", nil), pluginID, "/ping", actor)
	if cleanPostRec.Code != http.StatusOK {
		t.Fatalf("非脏 POST 代理失败: code=%d", cleanPostRec.Code)
	}
	if healthHits.Load() != 0 {
		t.Fatalf("未置位 runtimeStatusDirty 的代理请求不应调用 /_internal/health，实际=%d", healthHits.Load())
	}

	// 2. POST 代理保存配置返回 200：在响应头写回客户端之前，宿主运行态必须已经同步完成
	var (
		syncedBeforeWriteHeader bool
		dirtyBeforeWriteHeader  bool
	)
	postReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/proxy/"+pluginID+"/config", strings.NewReader(`{"enabled":true}`))
	postRec := &writeHeaderHookRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		onWriteHeader: func(code int) {
			if code != http.StatusOK {
				return
			}
			det := mgr.GetPluginDetail(pluginID)
			dirtyBeforeWriteHeader = mp.runtimeStatusDirty.Load()
			syncedBeforeWriteHeader = det != nil &&
				det.Enabled &&
				len(det.SidebarNav) == 1 && det.SidebarNav[0].NavKey == "demo-panel" &&
				len(det.CronJobs) == 1 && det.CronJobs[0].ID == "demo-sync" && det.CronJobs[0].Expr == "*/5 * * * *"
		},
	}
	mgr.ServeProxy(postRec, postReq, pluginID, "/config", actor)
	if postRec.Code != http.StatusOK {
		t.Fatalf("POST 代理保存配置失败: code=%d body=%s", postRec.Code, postRec.Body.String())
	}
	if !syncedBeforeWriteHeader {
		t.Fatalf("客户端收到 200 响应前宿主运行态尚未同步完成: detail=%+v", mgr.GetPluginDetail(pluginID))
	}
	if dirtyBeforeWriteHeader || mp.runtimeStatusDirty.Load() {
		t.Fatalf("runtimeStatusDirty 应在同步时被消费清零")
	}
	if healthHits.Load() != 1 {
		t.Fatalf("期望调用 1 次 /_internal/health，实际=%d", healthHits.Load())
	}
	lifecycleMu.Lock()
	gotEvents := append([]string(nil), lifecycleEvents...)
	lifecycleMu.Unlock()
	if len(gotEvents) != 1 || gotEvents[0] != pluginID+":config_updated" {
		t.Fatalf("enabled 变更后应触发 config_updated 生命周期回调，实际=%+v", gotEvents)
	}

	// 3. 上游返回 >= 400 时不触发同步，且不误消费 runtimeStatusDirty
	failReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/proxy/"+pluginID+"/config", strings.NewReader(`{"enabled":false,"fail_status":422}`))
	failRec := httptest.NewRecorder()
	mgr.ServeProxy(failRec, failReq, pluginID, "/config", actor)
	if failRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望上游返回 422，实际=%d", failRec.Code)
	}
	if healthHits.Load() != 1 {
		t.Fatalf("上游返回 >= 400 时不应调用 /_internal/health，实际=%d", healthHits.Load())
	}
	if !mp.runtimeStatusDirty.Load() {
		t.Fatalf("上游返回 >= 400 时不应误消费 runtimeStatusDirty")
	}

	// 4. runtimeStatusDirty 为 true 时，只读 GET（含 SSE 建连场景）不应偷走脏标记或阻塞调用 /_internal/health
	dirtyGetRec := httptest.NewRecorder()
	mgr.ServeProxy(dirtyGetRec, httptest.NewRequest(http.MethodGet, "/api/v1/plugin/proxy/"+pluginID+"/status", nil), pluginID, "/status", actor)
	if dirtyGetRec.Code != http.StatusOK {
		t.Fatalf("带脏标记时的 GET 代理失败: code=%d", dirtyGetRec.Code)
	}
	if healthHits.Load() != 1 {
		t.Fatalf("GET 代理不应触发 /_internal/health 同步，实际=%d", healthHits.Load())
	}
	if !mp.runtimeStatusDirty.Load() {
		t.Fatalf("GET 代理不应消费 runtimeStatusDirty")
	}

	// 5. PUT 代理保存配置返回 200（且客户端上下文提前取消）：使用独立带超时上下文完成同步，enabled/sidebar/cron 回落禁用态
	healthCtxOK.Store(false)
	putCtx, putCancel := context.WithCancel(context.Background())
	cancelClientReq = putCancel
	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/plugin/proxy/"+pluginID+"/config", strings.NewReader(`{"enabled":false}`)).WithContext(putCtx)
	putRec := httptest.NewRecorder()
	mgr.ServeProxy(putRec, putReq, pluginID, "/config", actor)
	putCancel()

	if healthHits.Load() != 2 {
		t.Fatalf("PUT 代理保存配置后应触发第 2 次 /_internal/health，实际=%d", healthHits.Load())
	}
	if !healthCtxOK.Load() {
		t.Fatalf("syncPluginRuntimeStatus 应使用独立带超时的上下文，不受客户端取消影响")
	}
	if mp.runtimeStatusDirty.Load() {
		t.Fatalf("PUT 代理保存配置后 runtimeStatusDirty 应被消费清零")
	}
	detAfterPut := mgr.GetPluginDetail(pluginID)
	if detAfterPut == nil ||
		detAfterPut.Enabled ||
		len(detAfterPut.SidebarNav) != 1 || detAfterPut.SidebarNav[0].NavKey != "demo-panel-v2" ||
		len(detAfterPut.CronJobs) != 1 || detAfterPut.CronJobs[0].ID != "demo-sync-v2" || detAfterPut.CronJobs[0].Expr != "0 */2 * * *" {
		t.Fatalf("PUT 代理更新配置后运行态未同步: %+v", detAfterPut)
	}

	// 6. 上游传输错误（502）不触发同步且不误消费 runtimeStatusDirty
	mp.runtimeStatusDirty.Store(true)
	errRT := &mockProxyRuntime{
		token: pluginToken,
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/_internal/health" {
				healthHits.Add(1)
			}
			return nil, errors.New("upstream closed connection")
		}),
	}
	mp.mu.Lock()
	mp.runtime = errRT
	mp.mu.Unlock()
	errRec := httptest.NewRecorder()
	mgr.ServeProxy(errRec, httptest.NewRequest(http.MethodPatch, "/api/v1/plugin/proxy/"+pluginID+"/config", strings.NewReader(`{"enabled":true}`)), pluginID, "/config", actor)
	if errRec.Code != http.StatusBadGateway {
		t.Fatalf("上游错误期望返回 502，实际=%d", errRec.Code)
	}
	if healthHits.Load() != 2 {
		t.Fatalf("上游 502 错误不应调用 /_internal/health，实际=%d", healthHits.Load())
	}
	if !mp.runtimeStatusDirty.Load() {
		t.Fatalf("上游 502 错误不应误消费 runtimeStatusDirty")
	}

	// 恢复正常 runtime 后，DELETE 成功写请求应能消费此前保留的 runtimeStatusDirty 并完成同步
	mp.mu.Lock()
	mp.runtime = rt
	mp.mu.Unlock()
	delRec := httptest.NewRecorder()
	mgr.ServeProxy(delRec, httptest.NewRequest(http.MethodDelete, "/api/v1/plugin/proxy/"+pluginID+"/item/1", nil), pluginID, "/item/1", actor)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE 代理请求失败: code=%d", delRec.Code)
	}
	if healthHits.Load() != 3 {
		t.Fatalf("DELETE 成功写请求应消费保留的 runtimeStatusDirty 并调用第 3 次 /_internal/health，实际=%d", healthHits.Load())
	}
	if mp.runtimeStatusDirty.Load() {
		t.Fatalf("DELETE 成功写请求后 runtimeStatusDirty 应清零")
	}
}
