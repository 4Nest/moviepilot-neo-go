package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue430_CronJobsClearAndNilSemantics(t *testing.T) {
	ctx := context.Background()
	mgr := newBatchH08Manager(t, nil)

	const (
		pluginID    = "CronClearDemo"
		pluginToken = "ephemeral-token-430"
	)

	manifestCron := pluginsdk.CronJobSpec{
		ID:   "manifest_job",
		Name: "Manifest Default Job",
		Expr: "* * * * *",
	}
	dynamicCron := pluginsdk.CronJobSpec{
		ID:   "dynamic_job",
		Name: "Dynamic Job",
		Expr: "* * * * *",
	}
	pausedCron := pluginsdk.CronJobSpec{
		ID:   "paused_job",
		Name: "Paused Empty Expr Job",
		Expr: "",
	}
	manifestNav := pluginsdk.SidebarNavItem{
		NavKey:     "cron-clear-panel",
		Title:      "Cron Clear Panel",
		Section:    "automation",
		Permission: "admin",
	}

	mp := newManagedPlugin(filepath.Join(mgr.cfg.PluginsDir, pluginID), pluginsdk.Manifest{
		ID:               pluginID,
		Name:             "Cron Clear Demo",
		Version:          "1.0.0",
		StorageNamespace: pluginID,
		CronJobs:         []pluginsdk.CronJobSpec{manifestCron},
		SidebarNav:       []pluginsdk.SidebarNavItem{manifestNav},
	})

	var (
		mu            sync.Mutex
		initResp      = pluginsdk.InitResponse{OK: true, Enabled: true}
		healthResp    = pluginsdk.HealthResponse{OK: true, PluginID: pluginID, Version: "1.0.0", Enabled: true}
		healthRawJSON string
		cronTriggered = make(chan string, 16)
	)

	rt := &mockProxyRuntime{
		token: pluginToken,
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.Path == "/_internal/init":
				mu.Lock()
				payload := initResp
				mu.Unlock()
				raw, err := json.Marshal(payload)
				if err != nil {
					t.Fatalf("marshal initResp 失败: %v", err)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(raw)),
					Request:    req,
				}, nil

			case req.URL.Path == "/_internal/health":
				mu.Lock()
				rawOverride := healthRawJSON
				payload := healthResp
				mu.Unlock()
				var raw []byte
				if rawOverride != "" {
					raw = []byte(rawOverride)
				} else {
					var err error
					raw, err = json.Marshal(payload)
					if err != nil {
						t.Fatalf("marshal healthResp 失败: %v", err)
					}
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(raw)),
					Request:    req,
				}, nil

			case strings.HasPrefix(req.URL.Path, "/_internal/cron/"):
				jobID := strings.TrimPrefix(req.URL.Path, "/_internal/cron/")
				cronTriggered <- jobID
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
	mp.enabled = true
	mp.runtime = rt
	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(pluginID)] = mp
	mgr.namespaceOwners[normalizeNamespaceKey(pluginID)] = pluginID
	mgr.mu.Unlock()

	lastFired := make(map[string]string)
	baseTime := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)

	expectCronTriggered := func(t *testing.T, wantJobID string) {
		t.Helper()
		select {
		case got := <-cronTriggered:
			if got != wantJobID {
				t.Fatalf("期望触发 cron=%q，实际=%q", wantJobID, got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("等待 cron=%q 触发超时", wantJobID)
		}
	}

	expectNoCronTriggered := func(t *testing.T, wait time.Duration) {
		t.Helper()
		select {
		case got := <-cronTriggered:
			t.Fatalf("期望不触发任何 cron，但实际触发了 %q", got)
		case <-time.After(wait):
		}
	}

	// 1. 初始状态继承 manifest 默认 cron；SavePluginConfig 触发 /_internal/init 返回 nil 时保持 manifest cron 不被覆盖
	mu.Lock()
	initResp = pluginsdk.InitResponse{OK: true, Enabled: true, CronJobs: nil}
	mu.Unlock()
	if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{"step": 1}); err != nil {
		t.Fatalf("SavePluginConfig(step=1) 失败: %v", err)
	}
	if det := mgr.GetPluginDetail(pluginID); det == nil || len(det.CronJobs) != 1 || det.CronJobs[0].ID != manifestCron.ID {
		t.Fatalf("Init 返回 CronJobs=nil 时应保留 manifest 默认 cron，实际: %+v", det)
	}

	// 2. Init 直接返回非 nil 空切片 []CronJobSpec{} 应清空 manifest 默认 cron，且调度器不再触发
	mu.Lock()
	initResp = pluginsdk.InitResponse{OK: true, Enabled: true, CronJobs: []pluginsdk.CronJobSpec{}}
	mu.Unlock()
	if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{"step": 2}); err != nil {
		t.Fatalf("SavePluginConfig(step=2) 失败: %v", err)
	}
	mp.mu.RLock()
	afterInitClear := mp.cronJobs
	mp.mu.RUnlock()
	if len(afterInitClear) != 0 {
		t.Fatalf("Init 返回 []CronJobSpec{} 后 mp.cronJobs 应为空，实际: %+v", afterInitClear)
	}
	mgr.tickCronOnce(ctx, baseTime, lastFired)
	expectNoCronTriggered(t, 120*time.Millisecond)

	// 3. Init 注册动态 cron -> 调度器正常触发
	mu.Lock()
	initResp = pluginsdk.InitResponse{OK: true, Enabled: true, CronJobs: []pluginsdk.CronJobSpec{dynamicCron}}
	mu.Unlock()
	if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{"step": 3}); err != nil {
		t.Fatalf("SavePluginConfig(step=3) 失败: %v", err)
	}
	mgr.tickCronOnce(ctx, baseTime.Add(time.Minute), lastFired)
	expectCronTriggered(t, dynamicCron.ID)

	// 4. Health 上报返回 nil 不覆盖已有动态 cron；旧插件缺省 cron_jobs 字段同样不覆盖
	mu.Lock()
	healthRawJSON = ""
	healthResp = pluginsdk.HealthResponse{OK: true, PluginID: pluginID, Version: "1.0.0", Enabled: true, CronJobs: nil}
	mu.Unlock()
	mgr.syncPluginRuntimeStatus(ctx, mp, rt)
	if det := mgr.GetPluginDetail(pluginID); det == nil || len(det.CronJobs) != 1 || det.CronJobs[0].ID != dynamicCron.ID {
		t.Fatalf("Health 返回 CronJobs=nil 时不应覆盖已有动态 cron，实际: %+v", det)
	}

	mu.Lock()
	healthRawJSON = `{"ok":true,"plugin_id":"CronClearDemo","version":"1.0.0","enabled":true,"uptime_sec":10}`
	mu.Unlock()
	mgr.syncPluginRuntimeStatus(ctx, mp, rt)
	if det := mgr.GetPluginDetail(pluginID); det == nil || len(det.CronJobs) != 1 || det.CronJobs[0].ID != dynamicCron.ID {
		t.Fatalf("旧插件 Health 缺省 cron_jobs 字段时不应覆盖已有动态 cron，实际: %+v", det)
	}

	// 5. Health 上报返回 []CronJobSpec{} 彻底清空动态 cron，且调度器不再触发
	mu.Lock()
	healthRawJSON = ""
	healthResp = pluginsdk.HealthResponse{
		OK:       true,
		PluginID: pluginID,
		Version:  "1.0.0",
		Enabled:  true,
		CronJobs: []pluginsdk.CronJobSpec{},
	}
	mu.Unlock()
	mgr.syncPluginRuntimeStatus(ctx, mp, rt)
	mp.mu.RLock()
	afterHealthClear := mp.cronJobs
	mp.mu.RUnlock()
	if len(afterHealthClear) != 0 {
		t.Fatalf("Health 返回 []CronJobSpec{} 后 mp.cronJobs 应为空，实际: %+v", afterHealthClear)
	}
	if det := mgr.GetPluginDetail(pluginID); det == nil || len(det.CronJobs) != 0 {
		t.Fatalf("Health 清空后 PluginDetail.CronJobs 应为空，实际: %+v", det)
	}
	mgr.tickCronOnce(ctx, baseTime.Add(2*time.Minute), lastFired)
	expectNoCronTriggered(t, 120*time.Millisecond)

	// 6. 向后兼容：空 Expr 的 cron job 仍被 tickCronOnce 跳过执行
	mu.Lock()
	healthResp = pluginsdk.HealthResponse{
		OK:       true,
		PluginID: pluginID,
		Version:  "1.0.0",
		Enabled:  true,
		CronJobs: []pluginsdk.CronJobSpec{pausedCron},
	}
	mu.Unlock()
	mgr.syncPluginRuntimeStatus(ctx, mp, rt)
	if det := mgr.GetPluginDetail(pluginID); det == nil || len(det.CronJobs) != 1 || det.CronJobs[0].ID != pausedCron.ID {
		t.Fatalf("空 Expr 占位 cron 应正常保留在运行态列表中，实际: %+v", det)
	}
	mgr.tickCronOnce(ctx, baseTime.Add(3*time.Minute), lastFired)
	expectNoCronTriggered(t, 120*time.Millisecond)

	// 7. 核查并锁定 SidebarNav 禁用再启用安全行为：
	//    启用态可见 -> 禁用且 RuntimeStatus 返回 SidebarNav=nil 时 GetSidebarNav 自动隐藏但不清空 mp.sidebarNav
	//    -> 重新启用仍返回 SidebarNav=nil 时自动恢复 manifest 侧栏入口。
	if navs := mgr.GetSidebarNav(true); len(navs) != 1 || navs[0].NavKey != manifestNav.NavKey {
		t.Fatalf("启用态应展示 manifest 侧栏入口，实际: %+v", navs)
	}
	mu.Lock()
	healthResp = pluginsdk.HealthResponse{
		OK:         true,
		PluginID:   pluginID,
		Version:    "1.0.0",
		Enabled:    false,
		SidebarNav: nil,
		CronJobs:   []pluginsdk.CronJobSpec{},
	}
	mu.Unlock()
	mgr.syncPluginRuntimeStatus(ctx, mp, rt)
	if navs := mgr.GetSidebarNav(true); len(navs) != 0 {
		t.Fatalf("插件禁用态 GetSidebarNav 应隐藏入口，实际: %+v", navs)
	}
	mp.mu.RLock()
	keptNavCount := len(mp.sidebarNav)
	mp.mu.RUnlock()
	if keptNavCount != 1 {
		t.Fatalf("禁用态返回 SidebarNav=nil 不应清空 mp.sidebarNav，实际 len=%d", keptNavCount)
	}
	mu.Lock()
	healthResp = pluginsdk.HealthResponse{
		OK:         true,
		PluginID:   pluginID,
		Version:    "1.0.0",
		Enabled:    true,
		SidebarNav: nil,
		CronJobs:   nil,
	}
	mu.Unlock()
	mgr.syncPluginRuntimeStatus(ctx, mp, rt)
	if navs := mgr.GetSidebarNav(true); len(navs) != 1 || navs[0].NavKey != manifestNav.NavKey {
		t.Fatalf("重新启用后返回 SidebarNav=nil 应自动恢复 manifest 侧栏入口，实际: %+v", navs)
	}
}

type issue430E2EPlugin struct {
	mu       sync.RWMutex
	enabled  bool
	initJobs []pluginsdk.CronJobSpec
	rtJobs   []pluginsdk.CronJobSpec
	cronHits chan string
}

func (p *issue430E2EPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: pluginsdk.CurrentAPIVersion,
		Runtime:    pluginsdk.RuntimeBinary,
		ID:         "Issue430E2E",
		Name:       "Issue 430 E2E",
		Version:    "1.0.0",
		Binary:     "issue430-e2e",
		CronJobs: []pluginsdk.CronJobSpec{
			{ID: "manifest_cron", Name: "Manifest Cron", Expr: "* * * * *"},
		},
	}
}

func (p *issue430E2EPlugin) Init(_ context.Context, _ *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.mu.RLock()
	en := p.enabled
	jobs := p.initJobs
	p.mu.RUnlock()
	return &pluginsdk.InitResponse{
		OK:       true,
		Enabled:  en,
		CronJobs: jobs,
	}, nil
}

func (p *issue430E2EPlugin) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return nil
}

func (p *issue430E2EPlugin) Stop(_ context.Context) error {
	return nil
}

func (p *issue430E2EPlugin) RuntimeStatus(_ context.Context) (bool, []pluginsdk.SidebarNavItem, []pluginsdk.CronJobSpec) {
	p.mu.RLock()
	en := p.enabled
	jobs := p.rtJobs
	p.mu.RUnlock()
	return en, nil, jobs
}

func (p *issue430E2EPlugin) OnCron(_ context.Context, jobID string) error {
	p.cronHits <- jobID
	return nil
}

// TestIssue430_WatchdogAndSDKServerE2EClearCronJobs 验证经由真实 pluginsdk.ServeWithOptions UDS 服务端
// 与 pluginhost Watchdog 周期心跳全链路：先注册动态 cron 并触发，再通过 RuntimeStatus 返回 []CronJobSpec{}
// 清空动态 cron，确保 Watchdog 心跳同步后 mp.cronJobs 清空且不再触发。
func TestIssue430_WatchdogAndSDKServerE2EClearCronJobs(t *testing.T) {
	tmpDir, err := os.MkdirTemp("/tmp", "mp-host-430-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	sock := filepath.Join(tmpDir, "e2e.sock")
	const token = "tok-e2e-430"

	plug := &issue430E2EPlugin{
		enabled: true,
		initJobs: []pluginsdk.CronJobSpec{
			{ID: "dyn_e2e", Name: "Dynamic E2E", Expr: "* * * * *"},
		},
		rtJobs: []pluginsdk.CronJobSpec{
			{ID: "dyn_e2e", Name: "Dynamic E2E", Expr: "* * * * *"},
		},
		cronHits: make(chan string, 8),
	}

	srvCtx, srvCancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- pluginsdk.ServeWithOptions(srvCtx, pluginsdk.ServeOptions{
			PluginID:     "Issue430E2E",
			PluginSocket: sock,
			HostToken:    token,
		}, plug)
	}()
	defer func() {
		srvCancel()
		select {
		case <-srvDone:
		case <-time.After(2 * time.Second):
		}
	}()

	for i := 0; i < 50; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mgr := newBatchH08Manager(t, nil)
	mgr.cfg.HealthInterval = 25 * time.Millisecond
	mgr.cfg.ResourceCheckInterval = time.Hour

	client, tr := makeUnixHTTPClientAndTransport(sock, 0)
	defer tr.CloseIdleConnections()

	rt := &binaryRuntime{
		socketPath: sock,
		token:      token,
		client:     client,
		transport:  tr,
	}

	manifest := plug.Manifest()
	mp := newManagedPlugin(filepath.Join(mgr.cfg.PluginsDir, manifest.ID), manifest)
	mp.state = StateRunning
	mp.enabled = true
	mp.startedAt = time.Now()
	mp.runtime = rt
	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(manifest.ID)] = mp
	mgr.namespaceOwners[normalizeNamespaceKey(manifest.ID)] = manifest.ID
	mgr.mu.Unlock()

	ctx := context.Background()
	// 通过 SavePluginConfig 经真实 UDS 调用 /_internal/init 注册动态 cron
	if err := mgr.SavePluginConfig(ctx, manifest.ID, map[string]any{"enabled": true}); err != nil {
		t.Fatalf("SavePluginConfig 失败: %v", err)
	}
	if det := mgr.GetPluginDetail(manifest.ID); det == nil || len(det.CronJobs) != 1 || det.CronJobs[0].ID != "dyn_e2e" {
		t.Fatalf("Init 后应注册动态 cron dyn_e2e，实际: %+v", det)
	}

	lastFired := make(map[string]string)
	t0 := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	mgr.tickCronOnce(ctx, t0, lastFired)
	select {
	case got := <-plug.cronHits:
		if got != "dyn_e2e" {
			t.Fatalf("期望触发 dyn_e2e，实际: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("等待 dyn_e2e 触发超时")
	}

	// 启动 Watchdog 周期心跳，将 RuntimeStatus 切换为 []CronJobSpec{} 清空动态 cron
	wdCtx, wdCancel := context.WithCancel(context.Background())
	wdDone := make(chan struct{})
	waitCh := make(chan error)
	go mgr.runWatchdog(wdCtx, mp, waitCh, wdDone)
	defer func() {
		wdCancel()
		select {
		case <-wdDone:
		case <-time.After(2 * time.Second):
		}
	}()

	plug.mu.Lock()
	plug.rtJobs = []pluginsdk.CronJobSpec{}
	plug.mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	cleared := false
	for time.Now().Before(deadline) {
		mp.mu.RLock()
		n := len(mp.cronJobs)
		mp.mu.RUnlock()
		if n == 0 {
			cleared = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !cleared {
		t.Fatalf("Watchdog 周期健康心跳未将 []CronJobSpec{} 同步清空 mp.cronJobs: %+v", mgr.GetPluginDetail(manifest.ID))
	}

	// 清空后调度器下一分钟不再触发
	mgr.tickCronOnce(ctx, t0.Add(time.Minute), lastFired)
	select {
	case got := <-plug.cronHits:
		t.Fatalf("Watchdog 清空 cron 后不应再触发，实际触发了 %q", got)
	case <-time.After(120 * time.Millisecond):
	}
}
