package pluginhost

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func attachMockSyncHookPlugin(mgr *Manager, id string, order int, hooks []string, srv *httptest.Server) {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	mgr.plugins[id] = &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:               id,
			Name:             id,
			Version:          "1.0.0",
			Order:            order,
			StorageNamespace: id,
			Hooks:            append([]string(nil), hooks...),
		},
		state:   StateRunning,
		enabled: true,
		runtime: &mockPluginRuntime{
			client: &http.Client{
				Transport: rewriteHostTransport{target: srv.URL, base: srv.Client().Transport},
			},
			token: "phase3-test-tok",
		},
	}
}

func newPhase3TestManager(t *testing.T, syncTimeout, resetTimeout time.Duration) *Manager {
	t.Helper()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)
	mgr, err := NewManager(Config{
		PluginsDir:                 pluginsDir,
		ConfigDir:                  tmpDir,
		SyncHookTimeout:            syncTimeout,
		PluginDataResetHookTimeout: resetTimeout,
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })
	return mgr
}

func TestIssue387Phase3_HostFeaturesAdvertised(t *testing.T) {
	mgr := newPhase3TestManager(t, 200*time.Millisecond, 200*time.Millisecond)
	features := mgr.HostFeatures()
	wants := []string{
		pluginsdk.HostFeatureSubscribeCompletionCheckHook,
		pluginsdk.HostFeatureSubscribeEpisodesRefreshHook,
		pluginsdk.HostFeatureResourcePipelineHooks,
		pluginsdk.HostFeatureTransferInterceptHook,
		pluginsdk.HostFeaturePluginDataResetHook,
	}
	for _, want := range wants {
		if !slices.Contains(features, want) {
			t.Fatalf("HostFeatures 缺少 %q，实际=%v", want, features)
		}
	}
}

func TestIssue387Phase3_CompletionCheck_OrderShortCircuitWhitelistAndFailOpen(t *testing.T) {
	ctx := context.Background()
	mgr := newPhase3TestManager(t, 80*time.Millisecond, 100*time.Millisecond)

	var callOrder []string
	var mu sync.Mutex
	record := func(name string) {
		mu.Lock()
		callOrder = append(callOrder, name)
		mu.Unlock()
	}

	// 插件 1（order=5）：故意超时，验证 fail-open 跳过并继续评估后续插件
	srvSlow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		record("SlowPlug")
		time.Sleep(250 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(pluginsdk.SubscribeCompletionCheckResponse{Cancel: true})
	}))
	defer srvSlow.Close()

	// 插件 2（order=10）：返回非法 JSON，验证 fail-open 继续
	srvBadJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		record("BadJSONPlug")
		_, _ = w.Write([]byte("{not-json"))
	}))
	defer srvBadJSON.Close()

	// 插件 3（order=20）：返回 cancel=true + 合法 next_state="P"（应短路不再调用 order=30）
	srvVeto := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		record("VetoPlug")
		_ = json.NewEncoder(w).Encode(pluginsdk.SubscribeCompletionCheckResponse{
			Cancel:    true,
			Source:    "EvidenceGuard",
			Reason:    "still airing",
			NextState: "p",
		})
	}))
	defer srvVeto.Close()

	// 插件 4（order=30）：短路后绝不应被调用
	var afterCalled atomic.Bool
	srvAfter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		record("AfterPlug")
		afterCalled.Store(true)
		_ = json.NewEncoder(w).Encode(pluginsdk.SubscribeCompletionCheckResponse{Cancel: false})
	}))
	defer srvAfter.Close()

	attachMockSyncHookPlugin(mgr, "AfterPlug", 30, []string{pluginsdk.HookSubscribeCompletionCheck}, srvAfter)
	attachMockSyncHookPlugin(mgr, "VetoPlug", 20, []string{pluginsdk.HookSubscribeCompletionCheck}, srvVeto)
	attachMockSyncHookPlugin(mgr, "BadJSONPlug", 10, []string{pluginsdk.HookSubscribeCompletionCheck}, srvBadJSON)
	attachMockSyncHookPlugin(mgr, "SlowPlug", 5, []string{pluginsdk.HookSubscribeCompletionCheck}, srvSlow)

	res := mgr.InvokeSubscribeCompletionCheck(ctx, domain.SubscribeCompletionCheckInput{
		Subscribe: domain.SubscribeHookSnapshot{SubscribeID: 42, Name: "Demo Show"},
		Trigger:   "ingest",
	})
	if !res.Cancel || res.Source != "EvidenceGuard" || res.NextState != "P" {
		t.Fatalf("期望 VetoPlug 短路否决并归一化 next_state=P，实际=%+v", res)
	}
	if afterCalled.Load() {
		t.Fatalf("首个否决插件返回后应短路，不应继续调用 AfterPlug")
	}
	if len(callOrder) != 3 || callOrder[0] != "SlowPlug" || callOrder[1] != "BadJSONPlug" || callOrder[2] != "VetoPlug" {
		t.Fatalf("插件执行顺序异常: %v", callOrder)
	}

	// 验证非法 next_state（如 "X" 或 "R"）被白名单剥离，但 cancel=true 保留
	mgr2 := newPhase3TestManager(t, 200*time.Millisecond, 100*time.Millisecond)
	srvInvalidState := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(pluginsdk.SubscribeCompletionCheckResponse{
			Cancel:    true,
			NextState: "DROP_TABLE",
			Reason:    "invalid state test",
		})
	}))
	defer srvInvalidState.Close()
	attachMockSyncHookPlugin(mgr2, "InvalidStatePlug", 10, []string{pluginsdk.HookSubscribeCompletionCheck}, srvInvalidState)
	res2 := mgr2.InvokeSubscribeCompletionCheck(ctx, domain.SubscribeCompletionCheckInput{
		Subscribe: domain.SubscribeHookSnapshot{SubscribeID: 99, Name: "Demo"},
	})
	if !res2.Cancel || res2.NextState != "" || res2.Source != "InvalidStatePlug" {
		t.Fatalf("非法 next_state 必须被清空且默认回填 pluginID，实际=%+v", res2)
	}
}

func TestIssue387Phase3_EpisodesRefresh_ChainAndRangeValidation(t *testing.T) {
	ctx := context.Background()
	mgr := newPhase3TestManager(t, 200*time.Millisecond, 100*time.Millisecond)

	// 插件 1（order=10）：从 12 覆写到 24，带 12h 租约
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.SubscribeEpisodesRefreshRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.TotalEpisode != 12 {
			t.Errorf("插件 1 期望看到初始 total_episode=12，实际=%d", req.TotalEpisode)
		}
		v := 24
		_ = json.NewEncoder(w).Encode(pluginsdk.SubscribeEpisodesRefreshResponse{
			Override:     true,
			TotalEpisode: &v,
			Source:       "SiteEvidence",
			Reason:       "observed E24",
			LeaseHours:   12,
		})
	}))
	defer srv1.Close()

	// 插件 2（order=20）：尝试返回越界值 99999，必须被宿主拒绝并保留前序 24
	var p2Saw24 atomic.Bool
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.SubscribeEpisodesRefreshRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.TotalEpisode == 24 && req.Source == "SiteEvidence" {
			p2Saw24.Store(true)
		}
		bad := domain.MaxSyncHookEpisodesTotal + 100
		_ = json.NewEncoder(w).Encode(pluginsdk.SubscribeEpisodesRefreshResponse{
			Override:     true,
			TotalEpisode: &bad,
			Source:       "BadBounds",
		})
	}))
	defer srv2.Close()

	// 插件 3（order=30）：基于前序有效值 24 再升级到 26，但传非法租约 999h 应被忽略保留前序有效租约 12h
	var p3Saw24 atomic.Bool
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.SubscribeEpisodesRefreshRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.TotalEpisode == 24 {
			p3Saw24.Store(true)
		}
		v := 26
		_ = json.NewEncoder(w).Encode(pluginsdk.SubscribeEpisodesRefreshResponse{
			Override:     true,
			TotalEpisode: &v,
			Source:       "FinalPlug",
			Reason:       "confirmed 26",
			LeaseHours:   999,
		})
	}))
	defer srv3.Close()

	attachMockSyncHookPlugin(mgr, "Plug3", 30, []string{pluginsdk.HookSubscribeEpisodesRefresh}, srv3)
	attachMockSyncHookPlugin(mgr, "Plug2", 20, []string{pluginsdk.HookSubscribeEpisodesRefresh}, srv2)
	attachMockSyncHookPlugin(mgr, "Plug1", 10, []string{pluginsdk.HookSubscribeEpisodesRefresh}, srv1)

	res := mgr.InvokeSubscribeEpisodesRefresh(ctx, domain.SubscribeEpisodesRefreshInput{
		Subscribe:            domain.SubscribeHookSnapshot{SubscribeID: 7, Name: "Season Show"},
		Trigger:              "scheduled_refresh",
		TotalEpisode:         12,
		ResolvedTotalEpisode: 12,
	})
	if !p2Saw24.Load() || !p3Saw24.Load() {
		t.Fatalf("串行链式执行中后继插件必须看到前序合法覆写 total_episode=24")
	}
	if !res.Override || res.TotalEpisode != 26 || res.Source != "FinalPlug" || res.LeaseHours != 12 {
		t.Fatalf("episodes_refresh 链式结果不符: %+v", res)
	}
}

func TestIssue387Phase3_ResourceSelection_FilterReorderRejectForgedAndSanitize(t *testing.T) {
	ctx := context.Background()
	mgr := newPhase3TestManager(t, 200*time.Millisecond, 100*time.Millisecond)

	var rawBody1 string
	// 插件 1（order=10）：通过 reject_ids 拒绝 c2，同时尝试在 selected_ids 中夹带伪造 ID "forged-evil"
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rawBody1 = string(b)
		_ = json.NewEncoder(w).Encode(pluginsdk.ResourceSelectionResponse{
			RejectIDs:   map[string]string{"c2": "deleted fingerprint"},
			SelectedIDs: []string{"c3", "forged-evil", "c1", "c3"},
			Source:      "FilterPlug1",
		})
	}))
	defer srv1.Close()

	// 插件 2（order=20）：验证只看到 [c3, c1] 且按重排顺序到达，再用 reject_list 淘汰 c1
	var p2IDs []string
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.ResourceSelectionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, c := range req.Candidates {
			p2IDs = append(p2IDs, c.CandidateID)
		}
		_ = json.NewEncoder(w).Encode(pluginsdk.ResourceSelectionResponse{
			RejectList: []pluginsdk.ResourceSelectionRejection{
				{CandidateID: "c1", Reason: "scope mismatch"},
				{CandidateID: "unknown-id", Reason: "should ignore"},
			},
			Source: "FilterPlug2",
		})
	}))
	defer srv2.Close()

	attachMockSyncHookPlugin(mgr, "Plug2", 20, []string{pluginsdk.HookResourceSelection}, srv2)
	attachMockSyncHookPlugin(mgr, "Plug1", 10, []string{pluginsdk.HookResourceSelection}, srv1)

	res := mgr.InvokeResourceSelection(ctx, domain.ResourceSelectionHookInput{
		Trigger: "search",
		Candidates: []domain.ResourceSelectionCandidate{
			{
				CandidateID: "c1",
				Title:       "Demo.S01E01 https://example.invalid/download?passkey=secret999&cookie=abc",
				Description: "from 10.20.30.40 passkey=secret999",
				SiteName:    "PublicTracker",
				InfoHash:    "0123456789abcdef0123456789abcdef01234567",
			},
			{CandidateID: "c2", Title: "Demo.S01E02", SiteName: "PublicTracker"},
			{CandidateID: "c3", Title: "Demo.S01E03", SiteName: "PublicTracker"},
		},
	})

	// 严禁泄露任何 URL / passkey / cookie / 内网 IP
	for _, forbidden := range []string{"secret999", "https://example.invalid", "10.20.30.40", "cookie=abc"} {
		if strings.Contains(rawBody1, forbidden) {
			t.Fatalf("resource.selection 入参泄露敏感信息 %q: %s", forbidden, rawBody1)
		}
	}
	if !slices.Equal(p2IDs, []string{"c3", "c1"}) {
		t.Fatalf("插件 2 期望收到经插件 1 过滤重排且剥离伪造 ID 后的 [c3, c1]，实际=%v", p2IDs)
	}
	if !res.Modified || !slices.Equal(res.SelectedIDs, []string{"c3"}) {
		t.Fatalf("最终入选结果异常: %+v", res)
	}
	if res.Rejected["c2"].Reason != "deleted fingerprint" || res.Rejected["c1"].Reason != "scope mismatch" {
		t.Fatalf("拒绝原因记录异常: %+v", res.Rejected)
	}
	if _, hasForged := res.Rejected["forged-evil"]; hasForged {
		t.Fatalf("伪造 ID 不应进入 rejected 结果集")
	}
}

func TestIssue387Phase3_SubmitDownloadAndTransferIntercept_ChainAndFailOpen(t *testing.T) {
	ctx := context.Background()
	mgr := newPhase3TestManager(t, 80*time.Millisecond, 100*time.Millisecond)

	// Submit: 超时插件 fail-open -> 正常插件 cancel=true
	srvTimeout := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(pluginsdk.ResourceSubmitResponse{Cancel: false})
	}))
	defer srvTimeout.Close()

	srvCancel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_internal/hook/resource-submit":
			_ = json.NewEncoder(w).Encode(pluginsdk.ResourceSubmitResponse{
				Cancel: true,
				Source: "SubmitGuard",
				Reason: "duplicate deleted hash",
			})
		case "/_internal/hook/resource-download":
			_ = json.NewEncoder(w).Encode(pluginsdk.ResourceDownloadResponse{
				Cancel:      false,
				MarkPending: true,
				Source:      "DownloadGuard",
				Reason:      "no hash pending",
			})
		case "/_internal/hook/transfer-intercept":
			_ = json.NewEncoder(w).Encode(pluginsdk.TransferInterceptResponse{
				Cancel: true,
				Source: "TransferGuard",
				Reason: "hold transfer",
			})
		}
	}))
	defer srvCancel.Close()

	hooks := []string{pluginsdk.HookResourceSubmit, pluginsdk.HookResourceDownload, pluginsdk.HookTransferIntercept}
	attachMockSyncHookPlugin(mgr, "SlowGuard", 10, hooks, srvTimeout)
	attachMockSyncHookPlugin(mgr, "ActiveGuard", 20, hooks, srvCancel)

	subRes := mgr.InvokeResourceSubmit(ctx, domain.ResourceSubmitHookInput{
		SubscribeID: 1,
		Downloader:  "qb",
		InfoHash:    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Title:       "Demo",
	})
	if !subRes.Cancel || subRes.Source != "SubmitGuard" {
		t.Fatalf("resource.submit 应 fail-open 跳过超时插件并命中 ActiveGuard 取消，实际=%+v", subRes)
	}

	dlRes := mgr.InvokeResourceDownload(ctx, domain.ResourceDownloadHookInput{
		SubscribeID: 1,
		HasHash:     false,
	})
	if dlRes.Cancel || !dlRes.MarkPending || dlRes.Source != "DownloadGuard" {
		t.Fatalf("resource.download 期望放行并透传 mark_pending=true，实际=%+v", dlRes)
	}

	tfRes := mgr.InvokeTransferIntercept(ctx, domain.TransferInterceptHookInput{
		Src:  "/downloads/a.mkv",
		Dest: "/media/a.mkv",
		Mode: "move",
	})
	if !tfRes.Cancel || tfRes.Source != "TransferGuard" {
		t.Fatalf("transfer.intercept 期望拦截取消，实际=%+v", tfRes)
	}
}

func TestIssue387Phase3_PluginDataReset_TargetOnlyAndProceedOnTimeoutOrError(t *testing.T) {
	ctx := context.Background()
	mgr := newPhase3TestManager(t, 100*time.Millisecond, 80*time.Millisecond)

	var targetCalled atomic.Int32
	var otherCalled atomic.Int32
	var gotReq pluginsdk.PluginDataResetRequest

	srvTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_internal/hook/plugin-data-reset" {
			targetCalled.Add(1)
			_ = json.NewDecoder(r.Body).Decode(&gotReq)
			_ = json.NewEncoder(w).Encode(pluginsdk.PluginDataResetResponse{OK: true, RestoredCount: 2})
			return
		}
		http.NotFound(w, r)
	}))
	defer srvTarget.Close()

	srvOther := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherCalled.Add(1)
		_ = json.NewEncoder(w).Encode(pluginsdk.PluginDataResetResponse{OK: true})
	}))
	defer srvOther.Close()

	attachMockSyncHookPlugin(mgr, "TargetPlug", 10, []string{pluginsdk.HookPluginDataReset}, srvTarget)
	attachMockSyncHookPlugin(mgr, "OtherPlug", 20, []string{pluginsdk.HookPluginDataReset}, srvOther)

	// 写入配置与 KV 数据以验证重置后会真正清空
	_ = mgr.saveConfig(ctx, "TargetPlug", map[string]any{"k": "v"})
	_ = mgr.setKV(ctx, "TargetPlug", "state", "saved")

	// ResetPlugin 在停止 mock 后调用 startPluginLocked（无真实二进制会返回启动错误，但配置与 KV 必须已清空且已回调目标插件）
	_ = mgr.ResetPlugin(ctx, "TargetPlug")
	if targetCalled.Load() != 1 {
		t.Fatalf("ResetPlugin 必须先调用目标插件 plugin.data.reset 一次，实际=%d", targetCalled.Load())
	}
	if otherCalled.Load() != 0 {
		t.Fatalf("ResetPlugin 严禁误调用其他插件，实际=%d", otherCalled.Load())
	}
	if gotReq.PluginID != "TargetPlug" || gotReq.ResetScope != "reset" {
		t.Fatalf("plugin.data.reset 入参异常: %+v", gotReq)
	}
	if cfg, _ := mgr.getConfig(ctx, "TargetPlug"); len(cfg) != 0 {
		t.Fatalf("ResetPlugin 后目标插件配置必须已清空，实际=%+v", cfg)
	}
	if _, found, _ := mgr.getKV(ctx, "TargetPlug", "state"); found {
		t.Fatalf("ResetPlugin 后目标插件 KV 必须已清空")
	}

	// 验证目标插件超时或报错时，宿主仍必须完成数据清空（绝不阻断管理员重置）
	srvHang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srvHang.Close()
	attachMockSyncHookPlugin(mgr, "HangPlug", 10, []string{pluginsdk.HookPluginDataReset}, srvHang)
	_ = mgr.saveConfig(ctx, "HangPlug", map[string]any{"hang": true})
	_ = mgr.setKV(ctx, "HangPlug", "k1", "v1")

	start := time.Now()
	_ = mgr.ResetPlugin(ctx, "HangPlug")
	if time.Since(start) > 2*time.Second {
		t.Fatalf("HangPlug 超时未受短超时约束，耗时=%v", time.Since(start))
	}
	if cfg, _ := mgr.getConfig(ctx, "HangPlug"); len(cfg) != 0 {
		t.Fatalf("插件超时后配置仍必须已清空，实际=%+v", cfg)
	}
	if _, found, _ := mgr.getKV(ctx, "HangPlug", "k1"); found {
		t.Fatalf("插件超时后 KV 仍必须已清空")
	}
}
