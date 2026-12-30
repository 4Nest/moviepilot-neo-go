package pluginhost

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// TestIssue563_OnlyOnceConvergenceContract 验证 Issue #563 核心宿主契约：
// 1. 用户通过宿主配置保存提交 onlyonce=true 时，首轮 Init 收到 reason="user_save"；
//    插件在 Init 内将 onlyonce 复位为 false 通过 PUT /host/v1/config 回写，并登记一次性任务；
// 2. 宿主检测到持久化配置变化后补发第二次收敛 Init，携带 reason="config_convergence" 与 onlyonce=false；
//    插件据此识别收敛重发，保留刚安排的一次性任务且不再重复回写；
// 3. 随后用户再次通过宿主配置保存触发 Init，收到 reason="user_save"，可正常取消旧 pending 任务或触发新一轮一次性执行。
func TestIssue563_OnlyOnceConvergenceContract(t *testing.T) {
	const (
		pluginID    = "OnlyOnceContract"
		pluginToken = "tok-issue563-onlyonce"
		ns          = pluginID + "_ns"
	)

	store := newIssue487ConfigStore(map[string]map[string]any{
		ns: {"enabled": true, "onlyonce": false, "cron_tag": "init"},
	})

	type initRecord struct {
		Reason   string
		OnlyOnce bool
		CronTag  string
	}

	var (
		mu              sync.Mutex
		bridge          http.Handler
		records         []initRecord
		bridgePutCount  int
		taskSeq         int
		pendingTaskID   string
		canceledTaskIDs []string
	)

	mgr, mp, br := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/_internal/init" {
			return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
		}
		var initReq pluginsdk.InitRequest
		_ = json.NewDecoder(req.Body).Decode(&initReq)

		cfg := deepCloneJSONMap(initReq.Config)
		onlyonce, _ := cfg["onlyonce"].(bool)
		cronTag, _ := cfg["cron_tag"].(string)

		mu.Lock()
		records = append(records, initRecord{
			Reason:   initReq.Reason,
			OnlyOnce: onlyonce,
			CronTag:  cronTag,
		})

		// 非宿主收敛轮（如 user_save / startup / reload）按上游语义先取消旧 pending 一次性任务；
		// 宿主收敛轮（config_convergence）保持幂等，保留同轮刚安排的 pending 一次性任务。
		if initReq.Reason != pluginsdk.InitReasonConfigConvergence && pendingTaskID != "" {
			canceledTaskIDs = append(canceledTaskIDs, pendingTaskID)
			pendingTaskID = ""
		}

		needScheduleOnce := onlyonce && initReq.Reason != pluginsdk.InitReasonConfigConvergence
		mu.Unlock()

		if needScheduleOnce {
			getRec := issue487DoBridgeConfigReq(bridge, http.MethodGet, pluginToken, nil, nil)
			if getRec.Code != http.StatusOK {
				t.Errorf("Init 内 GET /host/v1/config 失败: code=%d", getRec.Code)
			}
			etag := getRec.Header().Get("ETag")

			cfg["onlyonce"] = false
			putRec := issue487DoBridgeConfigReq(bridge, http.MethodPut, pluginToken, cfg, map[string]string{"If-Match": etag})
			if putRec.Code != http.StatusOK {
				t.Errorf("Init 内复位 onlyonce=false 回写失败: code=%d body=%s", putRec.Code, putRec.Body.String())
			}

			mu.Lock()
			bridgePutCount++
			taskSeq++
			pendingTaskID = fmt.Sprintf("once-%d", taskSeq)
			mu.Unlock()
		}

		enabled, _ := cfg["enabled"].(bool)
		return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
			OK:         true,
			Enabled:    enabled,
			SidebarNav: issue487SidebarForConfig(cfg),
			CronJobs:   issue487CronForConfig(cfg),
		}), nil
	})
	bridge = br

	// 阶段 1：用户保存 onlyonce=true
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{
		"enabled":  true,
		"onlyonce": true,
		"cron_tag": "run1",
	}); err != nil {
		t.Fatalf("阶段 1 SavePluginConfig 失败: %v", err)
	}

	mu.Lock()
	gotRecords1 := append([]initRecord(nil), records...)
	gotPut1 := bridgePutCount
	gotPending1 := pendingTaskID
	gotCanceled1 := append([]string(nil), canceledTaskIDs...)
	mu.Unlock()

	wantRecords1 := []initRecord{
		{Reason: pluginsdk.InitReasonUserSave, OnlyOnce: true, CronTag: "run1"},
		{Reason: pluginsdk.InitReasonConfigConvergence, OnlyOnce: false, CronTag: "run1"},
	}
	if !reflect.DeepEqual(gotRecords1, wantRecords1) {
		t.Fatalf("阶段 1 Init 序列不符: got=%+v want=%+v", gotRecords1, wantRecords1)
	}
	if gotPut1 != 1 {
		t.Fatalf("收敛轮不应重复回写配置，期望 PUT 次数=1，实际=%d", gotPut1)
	}
	if gotPending1 != "once-1" || len(gotCanceled1) != 0 {
		t.Fatalf("收敛轮不得取消刚安排的一次性任务: pending=%q canceled=%v", gotPending1, gotCanceled1)
	}
	if persisted := store.snapshot(ns); persisted["onlyonce"] != false {
		t.Fatalf("期望落盘 onlyonce 已复位为 false，实际=%v", persisted)
	}
	det := mgr.GetPluginDetail(pluginID)
	if det == nil || !det.Enabled || len(det.CronJobs) != 1 || det.CronJobs[0].ID != "job-run1" {
		t.Fatalf("阶段 1 收敛后宿主运行态异常: detail=%+v", det)
	}
	if mp.runtimeStatusDirty.Load() {
		t.Fatal("阶段 1 收敛完成后 runtimeStatusDirty 应清零")
	}

	// 阶段 2：用户再次保存配置（onlyonce=false，调整参数），应收到 user_save 并正常取消旧 pending 任务
	if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{
		"enabled":  true,
		"onlyonce": false,
		"cron_tag": "run2",
	}); err != nil {
		t.Fatalf("阶段 2 SavePluginConfig 失败: %v", err)
	}

	mu.Lock()
	gotRecords2 := append([]initRecord(nil), records...)
	gotPut2 := bridgePutCount
	gotPending2 := pendingTaskID
	gotCanceled2 := append([]string(nil), canceledTaskIDs...)
	mu.Unlock()

	if len(gotRecords2) != 3 || gotRecords2[2].Reason != pluginsdk.InitReasonUserSave {
		t.Fatalf("阶段 2 期望仅追加 1 次 user_save Init，实际=%+v", gotRecords2)
	}
	if gotPut2 != 1 {
		t.Fatalf("阶段 2 不应触发额外回写，实际 PUT 次数=%d", gotPut2)
	}
	if gotPending2 != "" || !reflect.DeepEqual(gotCanceled2, []string{"once-1"}) {
		t.Fatalf("阶段 2 用户主动保存应能正常取消 pending 任务 once-1: pending=%q canceled=%v", gotPending2, gotCanceled2)
	}

	// 阶段 3：用户再次提交 onlyonce=true，应正常安排新一次性任务 once-2 并在收敛轮保留
	if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{
		"enabled":  true,
		"onlyonce": true,
		"cron_tag": "run3",
	}); err != nil {
		t.Fatalf("阶段 3 SavePluginConfig 失败: %v", err)
	}

	mu.Lock()
	gotRecords3 := append([]initRecord(nil), records...)
	gotPut3 := bridgePutCount
	gotPending3 := pendingTaskID
	gotCanceled3 := append([]string(nil), canceledTaskIDs...)
	mu.Unlock()

	wantReasons3 := []string{
		pluginsdk.InitReasonUserSave,
		pluginsdk.InitReasonConfigConvergence,
		pluginsdk.InitReasonUserSave,
		pluginsdk.InitReasonUserSave,
		pluginsdk.InitReasonConfigConvergence,
	}
	gotReasons3 := make([]string, 0, len(gotRecords3))
	for _, r := range gotRecords3 {
		gotReasons3 = append(gotReasons3, r.Reason)
	}
	if !reflect.DeepEqual(gotReasons3, wantReasons3) {
		t.Fatalf("阶段 3 完整 reason 序列不符: got=%v want=%v", gotReasons3, wantReasons3)
	}
	if gotPut3 != 2 || gotPending3 != "once-2" || !reflect.DeepEqual(gotCanceled3, []string{"once-1"}) {
		t.Fatalf("阶段 3 状态异常: puts=%d pending=%q canceled=%v", gotPut3, gotPending3, gotCanceled3)
	}
	if persisted := store.snapshot(ns); persisted["onlyonce"] != false || persisted["cron_tag"] != "run3" {
		t.Fatalf("阶段 3 最终落盘配置异常: %v", persisted)
	}
}

// TestIssue563_FailedInitSupersededByBridgeUsesConfigConvergence 验证：
// 管理员提交坏配置（首轮 Init reason="user_save" 返回 ok=false）期间，
// 若内部 /host/v1/config 提交了更新的合法配置，宿主追赶同步该合法配置时应透传 reason="config_convergence"。
func TestIssue563_FailedInitSupersededByBridgeUsesConfigConvergence(t *testing.T) {
	const (
		pluginID    = "FailSupersededReason"
		pluginToken = "tok-issue563-superseded"
		ns          = pluginID + "_ns"
	)

	store := newIssue487ConfigStore(map[string]map[string]any{
		ns: {"source": "v0", "enabled": true},
	})
	badEntered := make(chan struct{})
	releaseBad := make(chan struct{})

	var (
		mu      sync.Mutex
		reasons []string
	)
	mgr, mp, bridge := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/_internal/init" {
			var initReq pluginsdk.InitRequest
			_ = json.NewDecoder(req.Body).Decode(&initReq)
			mu.Lock()
			reasons = append(reasons, initReq.Reason)
			mu.Unlock()
			if reject, _ := initReq.Config["reject"].(bool); reject {
				close(badEntered)
				<-releaseBad
				return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
					OK:      false,
					Message: "bad config",
				}), nil
			}
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
				OK:      true,
				Enabled: true,
			}), nil
		}
		if req.URL.Path == "/_internal/health" {
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.HealthResponse{
				OK:       true,
				PluginID: pluginID,
				Enabled:  true,
			}), nil
		}
		return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
	})
	mp.mu.Lock()
	mp.dir = ""
	mp.mu.Unlock()

	errCh := make(chan error, 1)
	go func() {
		errCh <- mgr.SavePluginConfig(context.Background(), pluginID, map[string]any{"reject": true})
	}()

	select {
	case <-badEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("等待坏配置进入 Init 超时")
	}

	rec := issue487DoBridgeConfigReq(bridge, http.MethodPut, pluginToken, map[string]any{"source": "bridge-ok", "enabled": true}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bridge 写合法配置失败: code=%d body=%s", rec.Code, rec.Body.String())
	}

	close(releaseBad)
	if err := <-errCh; err == nil {
		t.Fatal("期望坏配置 SavePluginConfig 返回错误")
	}

	mu.Lock()
	got := append([]string(nil), reasons...)
	mu.Unlock()
	want := []string{pluginsdk.InitReasonUserSave, pluginsdk.InitReasonConfigConvergence}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("失败后被 bridge 超越的同步 reason 序列不符: got=%v want=%v", got, want)
	}
}

type issue563TraceEntry struct {
	Reason   string `json:"reason"`
	OnlyOnce bool   `json:"onlyonce"`
}

func readIssue563TraceEntries(t *testing.T, tracePath string) []issue563TraceEntry {
	t.Helper()
	f, err := os.Open(tracePath)
	if err != nil {
		t.Fatalf("打开 trace 文件失败 (%s): %v", tracePath, err)
	}
	defer f.Close()
	var out []issue563TraceEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e issue563TraceEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("解析 trace 行失败 (%q): %v", line, err)
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("读取 trace 文件失败: %v", err)
	}
	return out
}

// TestIssue563_InitReasonAcrossLifecyclePathsRealProcess 通过真实插件子进程端到端验证全部触发路径的 reason 透传：
//   - StartAll / StartPlugin -> "startup"
//   - SavePluginConfig (onlyonce 回写) -> "user_save", "config_convergence"
//   - ReloadPlugin -> "reload"
//   - ResetPlugin -> "reload"
//   - Watchdog 崩溃退避自动拉起 -> "startup"
//   - SavePluginConfig 触发插件崩溃并自动回滚重启恢复 -> "user_save", "reload"
func TestIssue563_InitReasonAcrossLifecyclePathsRealProcess(t *testing.T) {
	sdkRoot, err := filepath.Abs("../../pkg/pluginsdk")
	if err != nil {
		t.Fatalf("定位 pkg/pluginsdk 失败: %v", err)
	}

	tmpRoot := t.TempDir()
	pluginsDir := filepath.Join(tmpRoot, "plugins")
	plugDir := filepath.Join(pluginsDir, "ReasonProbe")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}

	srcDir := t.TempDir()
	mainSrc := `package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type probe struct{}

func (p *probe) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    "binary",
		ID:         "ReasonProbe",
		Name:       "ReasonProbe",
		Version:    "1.0.0",
		Binary:     "reasonprobe",
		Permissions: []string{
			pluginsdk.PermConfigRead,
			pluginsdk.PermConfigWrite,
		},
	}
}

func (p *probe) Init(ctx context.Context, host *pluginsdk.HostClient, req pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	onlyonce, _ := req.Config["onlyonce"].(bool)
	crashOnInit, _ := req.Config["crash_on_init"].(bool)

	rec, _ := json.Marshal(map[string]any{
		"reason":   req.Reason,
		"onlyonce": onlyonce,
	})
	tracePath := filepath.Join(req.DataDir, "init_trace.jsonl")
	if f, err := os.OpenFile(tracePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		_, _ = f.Write(append(rec, '\n'))
		_ = f.Close()
	}

	if crashOnInit {
		os.Exit(2)
	}

	if onlyonce && req.Reason != pluginsdk.InitReasonConfigConvergence && host != nil {
		cfg := make(map[string]any, len(req.Config))
		for k, v := range req.Config {
			cfg[k] = v
		}
		cfg["onlyonce"] = false
		if err := host.ConfigSave(ctx, cfg); err != nil {
			return &pluginsdk.InitResponse{OK: false, Message: err.Error()}, nil
		}
	}

	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *probe) HandleAction(_ context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	if req.Action == "/crash" {
		go func() {
			time.Sleep(20 * time.Millisecond)
			os.Exit(1)
		}()
		return pluginsdk.OK(map[string]any{"crashing": true})
	}
	return pluginsdk.OK(map[string]any{"ok": true})
}

func (p *probe) Stop(_ context.Context) error { return nil }

func main() {
	_ = pluginsdk.Serve(&probe{})
}
`
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	goMod := "module reasonprobe\n\ngo 1.27\n\nrequire (\n\tgithub.com/4Nest/moviepilot-neo-go/pkg/pluginsdk v0.0.0\n\tgopkg.in/yaml.v3 v3.0.1 // indirect\n)\n\nreplace github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk => " + sdkRoot + "\n"
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if rawSum, err := os.ReadFile(filepath.Join(sdkRoot, "go.sum")); err == nil {
		_ = os.WriteFile(filepath.Join(srcDir, "go.sum"), rawSum, 0o644)
	}

	buildCmd := exec.Command("go", "build", "-o", filepath.Join(plugDir, "reasonprobe"), ".")
	buildCmd.Dir = srcDir
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("编译真实测试插件失败: %v\n%s", err, string(out))
	}

	manifestYAML := `api_version: 1
runtime: binary
id: ReasonProbe
name: ReasonProbe
version: 1.0.0
binary: reasonprobe
permissions:
  - config:read
  - config:write
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	store := newIssue487ConfigStore(nil)
	var watchdogRestarted atomic.Bool
	mgr, err := NewManager(Config{
		PluginsDir:            pluginsDir,
		ConfigDir:             tmpRoot,
		RunDir:                tmpRoot,
		Superuser:             "admin",
		StartTimeout:          5 * time.Second,
		HealthInterval:        2 * time.Second,
		ResourceCheckInterval: 5 * time.Second,
		RestartBaseBackoff:    50 * time.Millisecond,
		RestartMaxBackoff:     100 * time.Millisecond,
		MaxConsecutiveCrashes: 3,
	}, Capabilities{
		Config: store,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })

	ctx := context.Background()
	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatalf("Discover 失败: %v", err)
	}
	// 授予 config:read / config:write 权限以允许插件在 Init 内复位 onlyonce 回写
	if _, err := mgr.UpdatePluginGrants(ctx, "ReasonProbe", []string{
		pluginsdk.PermConfigRead,
		pluginsdk.PermConfigWrite,
	}, "admin"); err != nil {
		t.Fatalf("UpdatePluginGrants 失败: %v", err)
	}

	tracePath := filepath.Join(tmpRoot, "plugin_data", "ReasonProbe", "init_trace.jsonl")

	// 1. StartAll -> startup
	if err := mgr.StartAll(ctx); err != nil {
		t.Fatalf("StartAll 失败: %v", err)
	}

	// 2. SavePluginConfig(onlyonce=true) -> user_save + config_convergence
	if err := mgr.SavePluginConfig(ctx, "ReasonProbe", map[string]any{
		"enabled":  true,
		"onlyonce": true,
	}); err != nil {
		t.Fatalf("SavePluginConfig(onlyonce=true) 失败: %v", err)
	}

	// 3. ReloadPlugin -> reload
	if err := mgr.ReloadPlugin(ctx, "ReasonProbe"); err != nil {
		t.Fatalf("ReloadPlugin 失败: %v", err)
	}

	// 4. ResetPlugin -> reload
	if err := mgr.ResetPlugin(ctx, "ReasonProbe"); err != nil {
		t.Fatalf("ResetPlugin 失败: %v", err)
	}

	// 5. 触发子进程崩溃退出 -> Watchdog 自动拉起 -> startup
	beforeCount := len(readIssue563TraceEntries(t, tracePath))
	status, body, _, err := mgr.InvokeAction(ctx, "ReasonProbe", "/crash", http.MethodPost, nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("触发 /crash 失败: status=%d err=%v body=%s", status, err, string(body))
	}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		entries := readIssue563TraceEntries(t, tracePath)
		if len(entries) > beforeCount {
			if det := mgr.GetPluginDetail("ReasonProbe"); det != nil && det.State == StateRunning {
				watchdogRestarted.Store(true)
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !watchdogRestarted.Load() {
		t.Fatal("等待 Watchdog 崩溃自动拉起超时")
	}

	// 6. SavePluginConfig 坏配置导致插件崩溃 -> user_save 后宿主自动回滚并重启恢复 -> reload
	if err := mgr.SavePluginConfig(ctx, "ReasonProbe", map[string]any{
		"enabled":       true,
		"crash_on_init": true,
	}); err == nil {
		t.Fatal("期望 crash_on_init 导致 SavePluginConfig 返回错误")
	}
	if det := mgr.GetPluginDetail("ReasonProbe"); det == nil || det.State != StateRunning {
		t.Fatalf("坏配置回滚后插件应已恢复 running，实际=%+v", det)
	}

	entries := readIssue563TraceEntries(t, tracePath)
	gotReasons := make([]string, 0, len(entries))
	for _, e := range entries {
		gotReasons = append(gotReasons, e.Reason)
	}
	wantReasons := []string{
		pluginsdk.InitReasonStartup,           // 1. StartAll
		pluginsdk.InitReasonUserSave,          // 2a. SavePluginConfig(onlyonce=true)
		pluginsdk.InitReasonConfigConvergence, // 2b. Init 内回写 onlyonce=false 触发收敛
		pluginsdk.InitReasonReload,            // 3. ReloadPlugin
		pluginsdk.InitReasonReload,            // 4. ResetPlugin
		pluginsdk.InitReasonStartup,           // 5. Watchdog 崩溃退避自动拉起
		pluginsdk.InitReasonUserSave,          // 6a. SavePluginConfig(crash_on_init=true)
		pluginsdk.InitReasonReload,            // 6b. 坏配置崩溃回滚重启恢复
	}
	if !reflect.DeepEqual(gotReasons, wantReasons) {
		t.Fatalf("全生命周期 Init reason 序列不符:\ngot =%v\nwant=%v", gotReasons, wantReasons)
	}
	if !entries[1].OnlyOnce || entries[2].OnlyOnce {
		t.Fatalf("onlyonce 首轮与收敛轮状态不符: round1=%+v round2=%+v", entries[1], entries[2])
	}
}
