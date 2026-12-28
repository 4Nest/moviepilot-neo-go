package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// issue487ControllableConfigStore 提供可控阻塞与并发重入检测的配置存储替身，
// 用于确定性复现 /host/v1/config 与 L4 SavePluginConfig 双向竞态。
type issue487ControllableConfigStore struct {
	mu               sync.Mutex
	data             map[string]map[string]any
	saveOrder        []string
	activeSaves      atomic.Int32
	maxActiveSaves   atomic.Int32
	onSaveBeforeWait func(ns string, cfg map[string]any)
}

func newIssue487ConfigStore(initial map[string]map[string]any) *issue487ControllableConfigStore {
	cp := make(map[string]map[string]any, len(initial))
	for ns, cfg := range initial {
		cp[ns] = deepCloneJSONMap(cfg)
	}
	return &issue487ControllableConfigStore{data: cp}
}

func (s *issue487ControllableConfigStore) GetPluginConfig(_ context.Context, ns string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data[ns] == nil {
		return map[string]any{}, nil
	}
	return deepCloneJSONMap(s.data[ns]), nil
}

func (s *issue487ControllableConfigStore) SavePluginConfig(_ context.Context, ns string, cfg map[string]any) error {
	cur := s.activeSaves.Add(1)
	for {
		prev := s.maxActiveSaves.Load()
		if cur <= prev || s.maxActiveSaves.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer s.activeSaves.Add(-1)

	if s.onSaveBeforeWait != nil {
		s.onSaveBeforeWait(ns, deepCloneJSONMap(cfg))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = make(map[string]map[string]any)
	}
	s.data[ns] = deepCloneJSONMap(cfg)
	if src, ok := cfg["source"].(string); ok && src != "" {
		s.saveOrder = append(s.saveOrder, src)
	}
	return nil
}

func (s *issue487ControllableConfigStore) DeletePluginConfig(_ context.Context, ns string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, ns)
	return nil
}

func (s *issue487ControllableConfigStore) snapshot(ns string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return deepCloneJSONMap(s.data[ns])
}

func (s *issue487ControllableConfigStore) order() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.saveOrder...)
}

func issue487CronForConfig(cfg map[string]any) []pluginsdk.CronJobSpec {
	tag, _ := cfg["cron_tag"].(string)
	if tag == "" {
		return []pluginsdk.CronJobSpec{}
	}
	return []pluginsdk.CronJobSpec{{
		ID:   "job-" + tag,
		Name: "Job " + tag,
		Expr: "*/5 * * * *",
	}}
}

func issue487SidebarForConfig(cfg map[string]any) []pluginsdk.SidebarNavItem {
	tag, _ := cfg["cron_tag"].(string)
	if tag == "" {
		return []pluginsdk.SidebarNavItem{}
	}
	return []pluginsdk.SidebarNavItem{{
		NavKey:     "nav-" + tag,
		Title:      "Nav " + tag,
		Section:    "automation",
		Permission: "admin",
	}}
}

func newIssue487TestHarness(
	t *testing.T,
	store ConfigStore,
	pluginID string,
	pluginToken string,
	rtHandler func(req *http.Request) (*http.Response, error),
) (*Manager, *managedPlugin, http.Handler) {
	t.Helper()
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir: tmpDir,
		ConfigDir:  tmpDir,
		RunDir:     tmpDir,
		Superuser:  "admin",
	}, Capabilities{
		Config: store,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })

	mp := newManagedPlugin(filepath.Join(tmpDir, pluginID), pluginsdk.Manifest{
		ID:               pluginID,
		Name:             pluginID,
		Version:          "1.0.0",
		StorageNamespace: pluginID + "_ns",
		Permissions:      []string{pluginsdk.PermConfigRead, pluginsdk.PermConfigWrite},
		HTTPProxy:        pluginsdk.HTTPProxySpec{Enabled: true},
	})
	mp.grants = &PluginGrantRecord{
		PluginID: pluginID,
		Granted:  []string{pluginsdk.PermConfigRead, pluginsdk.PermConfigWrite},
	}
	rt := &mockProxyRuntime{
		token:     pluginToken,
		transport: roundTripFunc(rtHandler),
	}
	mp.state = StateRunning
	mp.runtime = rt
	mp.runtimeGen = 1

	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(pluginID)] = mp
	mgr.namespaceOwners[normalizeNamespaceKey(mp.manifest.StorageNamespace)] = pluginID
	mgr.mu.Unlock()
	mgr.registerPluginToken(mp, pluginToken)

	return mgr, mp, mgr.buildHostBridgeHandler()
}

func issue487DoBridgeConfigReq(
	handler http.Handler,
	method string,
	token string,
	payload map[string]any,
	headers map[string]string,
) *httptest.ResponseRecorder {
	var body io.Reader
	if payload != nil {
		raw, _ := json.Marshal(payload)
		body = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, "http://host/host/v1/config", body)
	req.Header.Set(pluginsdk.HeaderPluginToken, token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func issue487JSONResponse(req *http.Request, code int, body any) *http.Response {
	raw, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: code,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
		Request:    req,
	}
}

// TestIssue487_BridgeAndL4ConfigSerialization_BridgeFirstThenL4 验证：
// 内部 /host/v1/config 正在执行慢存储写入期间，并发发起 L4 SavePluginConfig 必须严格串行等待，
// 绝不出现并发重入存储或慢写入后落地覆盖新配置，且最终 Init/cron/enabled/dirty 状态与落盘一致。
func TestIssue487_BridgeAndL4ConfigSerialization_BridgeFirstThenL4(t *testing.T) {
	const (
		pluginID    = "RaceBridgeFirst"
		pluginToken = "tok-issue487-bridge-first"
		ns          = pluginID + "_ns"
	)

	bridgeSaveEntered := make(chan struct{})
	releaseBridgeSave := make(chan struct{})
	l4SaveEntered := make(chan struct{}, 1)

	store := newIssue487ConfigStore(map[string]map[string]any{
		ns: {"source": "init", "enabled": false, "cron_tag": "v0"},
	})
	store.onSaveBeforeWait = func(_ string, cfg map[string]any) {
		switch cfg["source"] {
		case "bridge":
			close(bridgeSaveEntered)
			<-releaseBridgeSave
		case "l4":
			select {
			case l4SaveEntered <- struct{}{}:
			default:
			}
		}
	}

	var (
		initMu      sync.Mutex
		lastInitCfg map[string]any
	)
	mgr, mp, bridge := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/_internal/init" {
			var initReq pluginsdk.InitRequest
			_ = json.NewDecoder(req.Body).Decode(&initReq)
			initMu.Lock()
			lastInitCfg = deepCloneJSONMap(initReq.Config)
			initMu.Unlock()
			enabled, _ := initReq.Config["enabled"].(bool)
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
				OK:         true,
				Enabled:    enabled,
				SidebarNav: issue487SidebarForConfig(initReq.Config),
				CronJobs:   issue487CronForConfig(initReq.Config),
			}), nil
		}
		return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
	})

	bridgeCfg := map[string]any{"source": "bridge", "enabled": false, "cron_tag": "bridge", "bridge_only": "a"}
	l4Cfg := map[string]any{"source": "l4", "enabled": true, "cron_tag": "l4", "l4_only": "b"}

	bridgeDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		bridgeDone <- issue487DoBridgeConfigReq(bridge, http.MethodPut, pluginToken, bridgeCfg, nil)
	}()

	select {
	case <-bridgeSaveEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 bridge 进入慢存储写超时")
	}

	l4Done := make(chan error, 1)
	go func() {
		l4Done <- mgr.SavePluginConfig(context.Background(), pluginID, l4Cfg)
	}()

	// bridge 未释放前，L4 必须阻塞在共享 per-storage-namespace 配置锁上，绝不能抢先进入 SavePluginConfig 存储层
	select {
	case <-l4SaveEntered:
		t.Fatal("bridge 持有命名空间配置锁写盘期间，L4 SavePluginConfig 不应并发进入底层存储")
	case <-time.After(80 * time.Millisecond):
	}

	close(releaseBridgeSave)

	rec := <-bridgeDone
	if rec.Code != http.StatusOK {
		t.Fatalf("bridge 写配置失败: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := <-l4Done; err != nil {
		t.Fatalf("L4 SavePluginConfig 失败: %v", err)
	}

	if maxActive := store.maxActiveSaves.Load(); maxActive != 1 {
		t.Fatalf("底层配置存储并发写入数必须严格为 1，实际=%d", maxActive)
	}
	gotOrder := store.order()
	if len(gotOrder) != 2 || gotOrder[0] != "bridge" || gotOrder[1] != "l4" {
		t.Fatalf("落盘写入顺序期望 [bridge l4]，实际=%v", gotOrder)
	}

	persisted := store.snapshot(ns)
	if !jsonMapsEqual(persisted, l4Cfg) {
		t.Fatalf("最终落盘配置期望 %v，实际=%v", l4Cfg, persisted)
	}
	initMu.Lock()
	gotInit := deepCloneJSONMap(lastInitCfg)
	initMu.Unlock()
	if !jsonMapsEqual(gotInit, persisted) {
		t.Fatalf("插件最后一次 Init 配置与最终落盘不一致: init=%v persisted=%v", gotInit, persisted)
	}

	det := mgr.GetPluginDetail(pluginID)
	if det == nil || !det.Enabled || len(det.CronJobs) != 1 || det.CronJobs[0].ID != "job-l4" || len(det.SidebarNav) != 1 || det.SidebarNav[0].NavKey != "nav-l4" {
		t.Fatalf("宿主运行态与最终落盘配置不一致: detail=%+v", det)
	}
	if mp.runtimeStatusDirty.Load() {
		t.Fatal("L4 覆盖更新并完成 Init 收敛后，旧 bridge 产生的 runtimeStatusDirty 应已被清零")
	}
}

// TestIssue487_BridgeAndL4ConfigSerialization_L4FirstThenBridge 验证反序竞态：
// L4 SavePluginConfig 先进入写盘并卡在写盘与 /_internal/init 期间，内部 /host/v1/config 发起更新；
// 1. 写盘阶段严格串行互斥；
// 2. Init 期间不持有存储锁（允许 bridge 无死锁写入）；
// 3. L4 Init 返回后自动检测到更新版本并追赶同步，确保插件 Init、cron、enabled、dirty 与最新落盘一致。
func TestIssue487_BridgeAndL4ConfigSerialization_L4FirstThenBridge(t *testing.T) {
	const (
		pluginID    = "RaceL4First"
		pluginToken = "tok-issue487-l4-first"
		ns          = pluginID + "_ns"
	)

	l4SaveEntered := make(chan struct{})
	releaseL4Save := make(chan struct{})
	bridgeSaveEntered := make(chan struct{}, 1)
	l4InitEntered := make(chan struct{}, 1)
	releaseL4Init := make(chan struct{})

	store := newIssue487ConfigStore(map[string]map[string]any{
		ns: {"source": "init", "enabled": false, "cron_tag": "v0"},
	})
	store.onSaveBeforeWait = func(_ string, cfg map[string]any) {
		switch cfg["source"] {
		case "l4":
			close(l4SaveEntered)
			<-releaseL4Save
		case "bridge":
			select {
			case bridgeSaveEntered <- struct{}{}:
			default:
			}
		}
	}

	var (
		initMu      sync.Mutex
		initHistory []string
		lastInitCfg map[string]any
	)
	mgr, mp, bridge := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/_internal/init" {
			var initReq pluginsdk.InitRequest
			_ = json.NewDecoder(req.Body).Decode(&initReq)
			src, _ := initReq.Config["source"].(string)
			if src == "l4" {
				select {
				case l4InitEntered <- struct{}{}:
				default:
				}
				<-releaseL4Init
			}
			initMu.Lock()
			initHistory = append(initHistory, src)
			lastInitCfg = deepCloneJSONMap(initReq.Config)
			initMu.Unlock()
			enabled, _ := initReq.Config["enabled"].(bool)
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
				OK:         true,
				Enabled:    enabled,
				SidebarNav: issue487SidebarForConfig(initReq.Config),
				CronJobs:   issue487CronForConfig(initReq.Config),
			}), nil
		}
		return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
	})

	l4Cfg := map[string]any{"source": "l4", "enabled": false, "cron_tag": "l4", "l4_field": "old"}
	bridgeCfg := map[string]any{"source": "bridge", "enabled": true, "cron_tag": "bridge", "bridge_field": "newest"}

	l4Done := make(chan error, 1)
	go func() {
		l4Done <- mgr.SavePluginConfig(context.Background(), pluginID, l4Cfg)
	}()

	select {
	case <-l4SaveEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 L4 进入慢存储写超时")
	}

	bridgeDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		bridgeDone <- issue487DoBridgeConfigReq(bridge, http.MethodPut, pluginToken, bridgeCfg, nil)
	}()

	// L4 写盘期间 bridge 必须串行等待
	select {
	case <-bridgeSaveEntered:
		t.Fatal("L4 持有命名空间配置锁写盘期间，bridge 不应并发进入底层存储")
	case <-time.After(80 * time.Millisecond):
	}

	// 放行 L4 写盘，使其进入 /_internal/init(l4Cfg)；此时 L4 已释放配置存储锁，bridge 应立即完成提交而不被 Init 阻塞
	close(releaseL4Save)

	select {
	case <-l4InitEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 L4 进入 /_internal/init 超时")
	}

	var bridgeRec *httptest.ResponseRecorder
	select {
	case bridgeRec = <-bridgeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("L4 执行 /_internal/init 期间，bridge 写入不应被阻塞或死锁")
	}
	if bridgeRec.Code != http.StatusOK {
		t.Fatalf("bridge 写配置失败: code=%d body=%s", bridgeRec.Code, bridgeRec.Body.String())
	}

	// 放行 L4 的首轮 /_internal/init(l4Cfg)，应自动检测到 bridgeCfg 版本前进并补发 /_internal/init(bridgeCfg)
	close(releaseL4Init)
	if err := <-l4Done; err != nil {
		t.Fatalf("L4 SavePluginConfig 收敛同步失败: %v", err)
	}

	if maxActive := store.maxActiveSaves.Load(); maxActive != 1 {
		t.Fatalf("底层配置存储并发写入数必须严格为 1，实际=%d", maxActive)
	}
	gotOrder := store.order()
	if len(gotOrder) != 2 || gotOrder[0] != "l4" || gotOrder[1] != "bridge" {
		t.Fatalf("落盘写入顺序期望 [l4 bridge]，实际=%v", gotOrder)
	}

	persisted := store.snapshot(ns)
	if !jsonMapsEqual(persisted, bridgeCfg) {
		t.Fatalf("最终落盘配置期望 %v，实际=%v", bridgeCfg, persisted)
	}

	initMu.Lock()
	gotHistory := append([]string(nil), initHistory...)
	gotLastInit := deepCloneJSONMap(lastInitCfg)
	initMu.Unlock()
	if len(gotHistory) != 2 || gotHistory[0] != "l4" || gotHistory[1] != "bridge" {
		t.Fatalf("期望插件先收到 l4 Init 再自动追赶 bridge Init，实际序列=%v", gotHistory)
	}
	if !jsonMapsEqual(gotLastInit, persisted) {
		t.Fatalf("插件最终运行态配置与落盘不一致: init=%v persisted=%v", gotLastInit, persisted)
	}

	det := mgr.GetPluginDetail(pluginID)
	if det == nil || !det.Enabled || len(det.CronJobs) != 1 || det.CronJobs[0].ID != "job-bridge" || len(det.SidebarNav) != 1 || det.SidebarNav[0].NavKey != "nav-bridge" {
		t.Fatalf("宿主运行态未收敛至最终落盘配置: detail=%+v", det)
	}
	if mp.runtimeStatusDirty.Load() {
		t.Fatal("收敛同步完成后 runtimeStatusDirty 应清零")
	}
}

// TestIssue487_BridgeConfigCAS_IfMatchRejectsStaleSnapshot 验证 /host/v1/config 的 ETag / If-Match CAS 保护：
// 过期快照写入必须被 412 Precondition Failed 拒绝，绝不静默覆盖 L4 新配置。
func TestIssue487_BridgeConfigCAS_IfMatchRejectsStaleSnapshot(t *testing.T) {
	const (
		pluginID    = "CASPlugin"
		pluginToken = "tok-issue487-cas"
		ns          = pluginID + "_ns"
	)

	store := newIssue487ConfigStore(map[string]map[string]any{
		ns: {"mode": "v0", "enabled": true},
	})
	mgr, _, bridge := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/_internal/init" {
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{OK: true, Enabled: true}), nil
		}
		return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
	})

	// 1. GET 读取当前配置与 ETag
	getRec := issue487DoBridgeConfigReq(bridge, http.MethodGet, pluginToken, nil, nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /host/v1/config 失败: code=%d", getRec.Code)
	}
	staleETag := getRec.Header().Get("ETag")
	staleRev := getRec.Header().Get("X-Config-Revision")
	if staleETag == "" || staleRev == "" {
		t.Fatalf("GET /host/v1/config 应返回 ETag 与 X-Config-Revision 头，实际 etag=%q rev=%q", staleETag, staleRev)
	}

	// 2. 管理员 L4 更新配置，推进版本号
	l4Cfg := map[string]any{"mode": "l4-v1", "enabled": true, "admin_key": "keep-me"}
	if err := mgr.SavePluginConfig(context.Background(), pluginID, l4Cfg); err != nil {
		t.Fatalf("L4 SavePluginConfig 失败: %v", err)
	}

	// 3. 携带旧 ETag 发起 PUT：必须返回 412 拒绝覆写，并附带最新 ETag
	stalePutRec := issue487DoBridgeConfigReq(bridge, http.MethodPut, pluginToken,
		map[string]any{"mode": "stale-overwrite"},
		map[string]string{"If-Match": staleETag},
	)
	if stalePutRec.Code != http.StatusPreconditionFailed {
		t.Fatalf("过期 If-Match 期望返回 412，实际 code=%d body=%s", stalePutRec.Code, stalePutRec.Body.String())
	}
	latestETag := stalePutRec.Header().Get("ETag")
	if latestETag == "" || latestETag == staleETag {
		t.Fatalf("412 响应应附带推进后的最新 ETag，stale=%q latest=%q", staleETag, latestETag)
	}
	if persisted := store.snapshot(ns); !jsonMapsEqual(persisted, l4Cfg) {
		t.Fatalf("过期快照不得覆盖 L4 配置: got=%v want=%v", persisted, l4Cfg)
	}

	// 4. 非法 If-Match 必须 fail-closed 拒绝，不能静默降级为无条件写入
	badIfMatchRec := issue487DoBridgeConfigReq(bridge, http.MethodPut, pluginToken,
		map[string]any{"mode": "bad-header"},
		map[string]string{"If-Match": `"not-a-valid-rev"`},
	)
	if badIfMatchRec.Code != http.StatusPreconditionFailed {
		t.Fatalf("非法 If-Match 期望返回 412，实际 code=%d", badIfMatchRec.Code)
	}

	// 5. 使用最新 ETag 重试写入：成功提交并推进版本号
	mergedCfg := map[string]any{"mode": "merged-v2", "enabled": true, "admin_key": "keep-me"}
	okPutRec := issue487DoBridgeConfigReq(bridge, http.MethodPut, pluginToken, mergedCfg,
		map[string]string{"If-Match": latestETag},
	)
	if okPutRec.Code != http.StatusOK {
		t.Fatalf("携带最新 ETag 写入应成功，实际 code=%d body=%s", okPutRec.Code, okPutRec.Body.String())
	}
	if okPutRec.Header().Get("ETag") == latestETag {
		t.Fatalf("成功写入后 ETag 应继续递增: before=%q after=%q", latestETag, okPutRec.Header().Get("ETag"))
	}
	if persisted := store.snapshot(ns); !jsonMapsEqual(persisted, mergedCfg) {
		t.Fatalf("CAS 写入成功后落盘配置不符: got=%v want=%v", persisted, mergedCfg)
	}
}

// TestIssue487_NoDeadlock_InitCallbackToHostConfigBridge 验证防死锁场景 1：
// 1) 插件在 /_internal/init 内同步回调 GET + PUT /host/v1/config 做配置迁移并回写，绝不死锁且最终收敛一致；
// 2) 极端插件每次 /_internal/init 都自增字段回写时，收敛循环受上界保护，绝不死循环。
func TestIssue487_NoDeadlock_InitCallbackToHostConfigBridge(t *testing.T) {
	t.Run("idempotent_migration_in_init", func(t *testing.T) {
		const (
			pluginID    = "InitCallbackMigrate"
			pluginToken = "tok-issue487-init-cb"
			ns          = pluginID + "_ns"
		)
		store := newIssue487ConfigStore(nil)
		var (
			bridge    http.Handler
			initCalls atomic.Int32
		)
		mgr, mp, br := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/_internal/init" {
				initCalls.Add(1)
				var initReq pluginsdk.InitRequest
				_ = json.NewDecoder(req.Body).Decode(&initReq)

				// 在 /_internal/init 内同步回调宿主 GET /host/v1/config
				getRec := issue487DoBridgeConfigReq(bridge, http.MethodGet, pluginToken, nil, nil)
				if getRec.Code != http.StatusOK {
					t.Errorf("Init 内同步 GET /host/v1/config 失败: code=%d", getRec.Code)
				}
				etag := getRec.Header().Get("ETag")

				cfg := deepCloneJSONMap(initReq.Config)
				if migrated, _ := cfg["migrated"].(bool); !migrated {
					cfg["migrated"] = true
					cfg["cron_tag"] = "migrated"
					putRec := issue487DoBridgeConfigReq(bridge, http.MethodPut, pluginToken, cfg, map[string]string{"If-Match": etag})
					if putRec.Code != http.StatusOK {
						t.Errorf("Init 内同步 PUT /host/v1/config 失败: code=%d body=%s", putRec.Code, putRec.Body.String())
					}
				}
				enabled, _ := cfg["enabled"].(bool)
				return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
					OK:         true,
					Enabled:    enabled,
					SidebarNav: issue487SidebarForConfig(cfg),
					CronJobs:   issue487CronForConfig(cfg),
				}), nil
			}
			return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
		})
		bridge = br

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{"enabled": true, "token": "abc"}); err != nil {
			t.Fatalf("Init 内同步回调 /host/v1/config 不应死锁或失败: %v", err)
		}

		wantPersisted := map[string]any{"enabled": true, "token": "abc", "migrated": true, "cron_tag": "migrated"}
		if got := store.snapshot(ns); !jsonMapsEqual(got, wantPersisted) {
			t.Fatalf("迁移回写后落盘配置不符: got=%v want=%v", got, wantPersisted)
		}
		if calls := initCalls.Load(); calls != 2 {
			t.Fatalf("期望 Init 先迁移回写再收敛 1 次共 2 次调用，实际=%d", calls)
		}
		det := mgr.GetPluginDetail(pluginID)
		if det == nil || !det.Enabled || len(det.CronJobs) != 1 || det.CronJobs[0].ID != "job-migrated" {
			t.Fatalf("宿主运行态未同步迁移后的配置: detail=%+v", det)
		}
		if mp.runtimeStatusDirty.Load() {
			t.Fatal("收敛后 runtimeStatusDirty 应已清零")
		}
	})

	t.Run("non_idempotent_init_write_is_bounded", func(t *testing.T) {
		const (
			pluginID    = "InitCallbackBounded"
			pluginToken = "tok-issue487-init-bounded"
		)
		store := newIssue487ConfigStore(nil)
		var (
			bridge    http.Handler
			initCalls atomic.Int32
		)
		mgr, _, br := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/_internal/init" {
				n := initCalls.Add(1)
				var initReq pluginsdk.InitRequest
				_ = json.NewDecoder(req.Body).Decode(&initReq)
				cfg := deepCloneJSONMap(initReq.Config)
				cfg["seq"] = float64(n)
				_ = issue487DoBridgeConfigReq(bridge, http.MethodPut, pluginToken, cfg, nil)
				return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
					OK:      true,
					Enabled: true,
				}), nil
			}
			return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
		})
		bridge = br

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{"enabled": true}); err != nil {
			t.Fatalf("每次 Init 都写盘的插件应在有界轮次内正常返回，实际报错: %v", err)
		}
		if calls := initCalls.Load(); calls > 4 {
			t.Fatalf("Init 收敛必须受上界保护避免无限循环，实际调用=%d", calls)
		}
	})
}

// TestIssue487_NoDeadlock_CrossProcessABBA_ProxyAndL4 验证防死锁场景 2（跨进程 AB-BA）：
// 插件在处理 /_proxy/config 时持有自身 pluginMu 并同步调用 PUT /host/v1/config；
// 与此同时管理员发起 SavePluginConfig -> /_internal/init（同样需获取 pluginMu）；
// 确定性构造 AB-BA 交错，验证绝不死锁且最终落盘与运行态完全一致。
func TestIssue487_NoDeadlock_CrossProcessABBA_ProxyAndL4(t *testing.T) {
	const (
		pluginID    = "ABBAGuard"
		pluginToken = "tok-issue487-abba"
		ns          = pluginID + "_ns"
	)

	store := newIssue487ConfigStore(map[string]map[string]any{
		ns: {"source": "init", "enabled": false, "cron_tag": "v0"},
	})

	var (
		pluginMu          sync.Mutex
		pluginCfg         = map[string]any{"source": "init", "enabled": false, "cron_tag": "v0"}
		proxyHoldingMu    = make(chan struct{})
		l4InitWaitingOnMu = make(chan struct{})
		bridge            http.Handler
	)

	mgr, _, br := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/_proxy/config":
			var reqCfg map[string]any
			_ = json.NewDecoder(req.Body).Decode(&reqCfg)

			pluginMu.Lock()
			close(proxyHoldingMu)
			// 等 L4 已进入 /_internal/init 且准备抢 pluginMu（构成经典 AB-BA 死锁触发点）
			<-l4InitWaitingOnMu
			rec := issue487DoBridgeConfigReq(bridge, http.MethodPut, pluginToken, reqCfg, nil)
			if rec.Code != http.StatusOK {
				pluginMu.Unlock()
				return issue487JSONResponse(req, http.StatusInternalServerError, map[string]any{"success": false}), nil
			}
			pluginCfg = deepCloneJSONMap(reqCfg)
			pluginMu.Unlock()
			return issue487JSONResponse(req, http.StatusOK, map[string]any{"success": true}), nil

		case "/_internal/init":
			var initReq pluginsdk.InitRequest
			_ = json.NewDecoder(req.Body).Decode(&initReq)
			select {
			case <-l4InitWaitingOnMu:
			default:
				close(l4InitWaitingOnMu)
			}
			pluginMu.Lock()
			pluginCfg = deepCloneJSONMap(initReq.Config)
			cur := deepCloneJSONMap(pluginCfg)
			pluginMu.Unlock()
			enabled, _ := cur["enabled"].(bool)
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
				OK:         true,
				Enabled:    enabled,
				SidebarNav: issue487SidebarForConfig(cur),
				CronJobs:   issue487CronForConfig(cur),
			}), nil

		case "/_internal/health":
			pluginMu.Lock()
			cur := deepCloneJSONMap(pluginCfg)
			pluginMu.Unlock()
			enabled, _ := cur["enabled"].(bool)
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.HealthResponse{
				OK:         true,
				PluginID:   pluginID,
				Enabled:    enabled,
				SidebarNav: issue487SidebarForConfig(cur),
				CronJobs:   issue487CronForConfig(cur),
			}), nil
		}
		return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
	})
	bridge = br

	proxyCfg := map[string]any{"source": "proxy", "enabled": true, "cron_tag": "proxy"}
	l4Cfg := map[string]any{"source": "l4", "enabled": false, "cron_tag": "l4"}

	proxyDone := make(chan int, 1)
	go func() {
		raw, _ := json.Marshal(proxyCfg)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/proxy/"+pluginID+"/config", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		mgr.ServeProxy(rec, req, pluginID, "/config", ProxyActor{Username: "admin", Role: "admin", IsSuperuser: true})
		proxyDone <- rec.Code
	}()

	select {
	case <-proxyHoldingMu:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 proxy 获取 pluginMu 超时")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	l4Done := make(chan error, 1)
	go func() {
		l4Done <- mgr.SavePluginConfig(ctx, pluginID, l4Cfg)
	}()

	select {
	case err := <-l4Done:
		if err != nil {
			t.Fatalf("跨进程 AB-BA 并发下 SavePluginConfig 失败: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("检测到跨进程 AB-BA 死锁：SavePluginConfig 未能在超时内完成")
	}

	select {
	case code := <-proxyDone:
		if code != http.StatusOK {
			t.Fatalf("ServeProxy 返回非 200: code=%d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("检测到跨进程 AB-BA 死锁：ServeProxy 未能在超时内完成")
	}

	// 验证最终落盘配置、插件内存配置与宿主运行态三者严格一致
	persisted := store.snapshot(ns)
	pluginMu.Lock()
	memCfg := deepCloneJSONMap(pluginCfg)
	pluginMu.Unlock()
	if !jsonMapsEqual(persisted, memCfg) {
		t.Fatalf("落盘配置与插件内存配置不一致: persisted=%v mem=%v", persisted, memCfg)
	}
	wantEnabled, _ := persisted["enabled"].(bool)
	wantCronTag, _ := persisted["cron_tag"].(string)
	det := mgr.GetPluginDetail(pluginID)
	if det == nil || det.Enabled != wantEnabled || len(det.CronJobs) != 1 || det.CronJobs[0].ID != "job-"+wantCronTag {
		t.Fatalf("宿主运行态与最终落盘配置不一致: persisted=%v detail=%+v", persisted, det)
	}
}

// TestIssue487_FailedL4InitDoesNotRollbackNewerBridgeCommit 验证：
// L4 写入坏配置导致 Init 失败期间，若内部 /host/v1/config 已提交了更新的合法配置，
// 回滚路径必须通过 CAS 检测到版本推进，严禁拿更早的 oldSnapshot 抹掉更新配置，并同步最新落盘配置至运行时。
func TestIssue487_FailedL4InitDoesNotRollbackNewerBridgeCommit(t *testing.T) {
	const (
		pluginID    = "RollbackCAS"
		pluginToken = "tok-issue487-rb-cas"
		ns          = pluginID + "_ns"
	)

	v0Cfg := map[string]any{"source": "v0", "enabled": false, "cron_tag": "v0"}
	badCfg := map[string]any{"source": "l4-bad", "enabled": false, "reject": true}
	freshCfg := map[string]any{"source": "bridge-fresh", "enabled": true, "cron_tag": "fresh"}

	store := newIssue487ConfigStore(map[string]map[string]any{ns: v0Cfg})
	badInitEntered := make(chan struct{})
	releaseBadInit := make(chan struct{})

	var (
		initMu      sync.Mutex
		lastGoodCfg map[string]any
	)
	mgr, mp, bridge := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/_internal/init" {
			var initReq pluginsdk.InitRequest
			_ = json.NewDecoder(req.Body).Decode(&initReq)
			if reject, _ := initReq.Config["reject"].(bool); reject {
				close(badInitEntered)
				<-releaseBadInit
				return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
					OK:      false,
					Message: "invalid admin config",
				}), nil
			}
			initMu.Lock()
			lastGoodCfg = deepCloneJSONMap(initReq.Config)
			initMu.Unlock()
			enabled, _ := initReq.Config["enabled"].(bool)
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
				OK:         true,
				Enabled:    enabled,
				SidebarNav: issue487SidebarForConfig(initReq.Config),
				CronJobs:   issue487CronForConfig(initReq.Config),
			}), nil
		}
		if req.URL.Path == "/_internal/health" {
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.HealthResponse{OK: true, PluginID: pluginID, Enabled: true}), nil
		}
		return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
	})
	// mock 测试不触发真实子进程重启恢复
	mp.mu.Lock()
	mp.dir = ""
	mp.mu.Unlock()

	l4ErrCh := make(chan error, 1)
	go func() {
		l4ErrCh <- mgr.SavePluginConfig(context.Background(), pluginID, badCfg)
	}()

	select {
	case <-badInitEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 badCfg 进入 Init 超时")
	}

	// 并发通过内部 bridge 提交更新的合法配置 freshCfg
	rec := issue487DoBridgeConfigReq(bridge, http.MethodPut, pluginToken, freshCfg, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bridge 提交 freshCfg 失败: code=%d body=%s", rec.Code, rec.Body.String())
	}

	close(releaseBadInit)
	err := <-l4ErrCh
	if err == nil || !strings.Contains(err.Error(), "invalid admin config") {
		t.Fatalf("期望 SavePluginConfig 返回拒绝错误，实际: %v", err)
	}

	// 盘上必须保持 freshCfg，绝不可被回滚成 v0Cfg
	persisted := store.snapshot(ns)
	if !jsonMapsEqual(persisted, freshCfg) {
		t.Fatalf("失败回滚不得覆盖更新的 bridge 提交: got=%v want=%v", persisted, freshCfg)
	}
	initMu.Lock()
	gotGood := deepCloneJSONMap(lastGoodCfg)
	initMu.Unlock()
	if !jsonMapsEqual(gotGood, freshCfg) {
		t.Fatalf("期望宿主将 freshCfg 同步到运行中插件，实际=%v", gotGood)
	}
	det := mgr.GetPluginDetail(pluginID)
	if det == nil || !det.Enabled || len(det.CronJobs) != 1 || det.CronJobs[0].ID != "job-fresh" {
		t.Fatalf("宿主运行态未对齐 freshCfg: detail=%+v", det)
	}
}

// TestIssue487_StaleHealthResponseDoesNotOverwriteNewerL4Init 验证：
// 在 /_internal/health 飞行期间若有更新的 L4 SavePluginConfig 完成，
// 延迟返回的旧健康响应绝不可覆写宿主更新后的 enabled / cronJobs 状态。
func TestIssue487_StaleHealthResponseDoesNotOverwriteNewerL4Init(t *testing.T) {
	const (
		pluginID    = "StaleHealthGuard"
		pluginToken = "tok-issue487-stale-health"
		ns          = pluginID + "_ns"
	)

	store := newIssue487ConfigStore(map[string]map[string]any{
		ns: {"enabled": false, "cron_tag": "old"},
	})
	healthEntered := make(chan struct{})
	releaseHealth := make(chan struct{})

	mgr, mp, _ := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/_internal/health":
			close(healthEntered)
			<-releaseHealth
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.HealthResponse{
				OK:         true,
				PluginID:   pluginID,
				Enabled:    false,
				SidebarNav: []pluginsdk.SidebarNavItem{{NavKey: "nav-old", Title: "Old", Section: "automation", Permission: "admin"}},
				CronJobs:   []pluginsdk.CronJobSpec{{ID: "job-old", Name: "Old", Expr: "*/10 * * * *"}},
			}), nil
		case "/_internal/init":
			var initReq pluginsdk.InitRequest
			_ = json.NewDecoder(req.Body).Decode(&initReq)
			enabled, _ := initReq.Config["enabled"].(bool)
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
				OK:         true,
				Enabled:    enabled,
				SidebarNav: issue487SidebarForConfig(initReq.Config),
				CronJobs:   issue487CronForConfig(initReq.Config),
			}), nil
		}
		return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
	})

	mp.mu.RLock()
	rt := mp.runtime
	mp.mu.RUnlock()

	syncDone := make(chan struct{})
	go func() {
		mgr.syncPluginRuntimeStatus(context.Background(), mp, rt)
		close(syncDone)
	}()

	select {
	case <-healthEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 syncPluginRuntimeStatus 调用 /_internal/health 超时")
	}

	// 在旧 health 飞行期间，L4 将配置更新为 enabled=true / job-new
	if err := mgr.SavePluginConfig(context.Background(), pluginID, map[string]any{
		"enabled":  true,
		"cron_tag": "new",
	}); err != nil {
		t.Fatalf("L4 SavePluginConfig 失败: %v", err)
	}

	// 放行旧 health 响应
	close(releaseHealth)
	<-syncDone

	det := mgr.GetPluginDetail(pluginID)
	if det == nil || !det.Enabled || len(det.CronJobs) != 1 || det.CronJobs[0].ID != "job-new" || len(det.SidebarNav) != 1 || det.SidebarNav[0].NavKey != "nav-new" {
		t.Fatalf("过期的 /_internal/health 响应覆写了较新的 L4 Init 状态: detail=%+v", det)
	}
	if rev := mgr.configRevision(ns); rev == 0 {
		t.Fatalf("配置修订版本应已递增，实际=%s", strconv.FormatUint(rev, 10))
	}
}
