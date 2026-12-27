package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue392CapturedLog struct {
	Scope  string
	Level  string
	Msg    string
	Fields map[string]any
}

type issue392MemLogSink struct {
	mu   sync.Mutex
	logs []issue392CapturedLog
}

func (s *issue392MemLogSink) WritePluginLog(scope, level, msg string, fields map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]any, len(fields))
	for k, v := range fields {
		cp[k] = v
	}
	s.logs = append(s.logs, issue392CapturedLog{Scope: scope, Level: level, Msg: msg, Fields: cp})
}

func (s *issue392MemLogSink) snapshot() []issue392CapturedLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]issue392CapturedLog, len(s.logs))
	copy(out, s.logs)
	return out
}

type issue392BasicSubscribeGW struct{}

func (issue392BasicSubscribeGW) ListSubscribes(context.Context, string) ([]pluginsdk.SubscribeItem, error) {
	return nil, nil
}
func (issue392BasicSubscribeGW) UserHasSubscribe(context.Context, pluginsdk.SubscribeExistsRequest) (bool, error) {
	return false, nil
}
func (issue392BasicSubscribeGW) AddSubscribe(context.Context, pluginsdk.AddSubscribeRequest) (*pluginsdk.AddSubscribeResponse, error) {
	return &pluginsdk.AddSubscribeResponse{Success: true}, nil
}
func (issue392BasicSubscribeGW) AddSubscribeHistory(context.Context, pluginsdk.AddSubscribeRequest) error {
	return nil
}
func (issue392BasicSubscribeGW) DeleteUserSubscribes(context.Context, string) (*pluginsdk.DeleteUserSubscribesResponse, error) {
	return &pluginsdk.DeleteUserSubscribesResponse{}, nil
}

type issue392StubSubscribeMutationGW struct {
	issue392BasicSubscribeGW
	mu             sync.Mutex
	lastPluginID   string
	refreshFn      func(ctx context.Context, pluginID string, req pluginsdk.RefreshSubscribeProgressRequest) (*pluginsdk.SubscribeMutationResponse, error)
	backfillFn     func(ctx context.Context, pluginID string, req pluginsdk.BackfillSubscribeEpisodesRequest) (*pluginsdk.SubscribeMutationResponse, error)
	bestVersionFn  func(ctx context.Context, pluginID string, req pluginsdk.MutateSubscribeBestVersionRequest) (*pluginsdk.SubscribeMutationResponse, error)
}

func (g *issue392StubSubscribeMutationGW) RefreshSubscribeProgress(ctx context.Context, pluginID string, req pluginsdk.RefreshSubscribeProgressRequest) (*pluginsdk.SubscribeMutationResponse, error) {
	g.mu.Lock()
	g.lastPluginID = pluginID
	g.mu.Unlock()
	if g.refreshFn != nil {
		return g.refreshFn(ctx, pluginID, req)
	}
	lack := 0
	return &pluginsdk.SubscribeMutationResponse{
		Success: true,
		Message: "ok",
		Subscribe: &pluginsdk.SubscribeItem{
			ID:                   req.SubscribeID,
			Name:                 "Sample Show",
			State:                "R",
			LackEpisode:          &lack,
			CompletedEpisodes:    []int{1, 2},
			BestVersionSatisfied: false,
		},
	}, nil
}

func (g *issue392StubSubscribeMutationGW) BackfillSubscribeEpisodes(ctx context.Context, pluginID string, req pluginsdk.BackfillSubscribeEpisodesRequest) (*pluginsdk.SubscribeMutationResponse, error) {
	g.mu.Lock()
	g.lastPluginID = pluginID
	g.mu.Unlock()
	if g.backfillFn != nil {
		return g.backfillFn(ctx, pluginID, req)
	}
	lack := 0
	return &pluginsdk.SubscribeMutationResponse{
		Success: true,
		Message: "ok",
		Subscribe: &pluginsdk.SubscribeItem{
			ID:                           req.SubscribeID,
			Name:                         "Sample Show",
			State:                        "R",
			LackEpisode:                  &lack,
			CompletedEpisodes:            req.Episodes,
			BestVersionSatisfied:         req.MarkBestSatisfied,
			BestVersionSatisfiedEpisodes: req.Episodes,
		},
	}, nil
}

func (g *issue392StubSubscribeMutationGW) MutateSubscribeBestVersion(ctx context.Context, pluginID string, req pluginsdk.MutateSubscribeBestVersionRequest) (*pluginsdk.SubscribeMutationResponse, error) {
	g.mu.Lock()
	g.lastPluginID = pluginID
	g.mu.Unlock()
	if g.bestVersionFn != nil {
		return g.bestVersionFn(ctx, pluginID, req)
	}
	sat := req.Action == pluginsdk.SubscribeBestVersionActionMarkSatisfied
	var satEps []int
	if sat {
		satEps = req.Episodes
	}
	return &pluginsdk.SubscribeMutationResponse{
		Success:  true,
		Archived: sat && req.ArchiveIfComplete,
		Subscribe: &pluginsdk.SubscribeItem{
			ID:                           req.SubscribeID,
			Name:                         "Sample Show",
			State:                        "R",
			BestVersionSatisfied:         sat,
			BestVersionSatisfiedEpisodes: satEps,
		},
	}, nil
}

func TestIssue392HostBridgeSubscribeMutationAuthAuditAndErrors(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. 未实现 SubscribeMutationGateway 时不应宣告 subscribe.mutation.v1
	mgrBasic, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Subscribes: issue392BasicSubscribeGW{},
	})
	if err != nil {
		t.Fatalf("NewManager basic failed: %v", err)
	}
	defer mgrBasic.Shutdown(context.Background())
	if slices.Contains(mgrBasic.HostFeatures(), pluginsdk.HostFeatureSubscribeMutation) {
		t.Fatalf("basic SubscribeGateway 不应宣告 %q", pluginsdk.HostFeatureSubscribeMutation)
	}

	// 2. 启动带 SubscribeMutationGateway 与审计日志捕获的 UDS Host Bridge
	logSink := &issue392MemLogSink{}
	gw := &issue392StubSubscribeMutationGW{}
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Subscribes: gw,
		LogSink:    logSink,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureSubscribeMutation) {
		t.Fatalf("应宣告 %q，实际=%v", pluginsdk.HostFeatureSubscribeMutation, mgr.HostFeatures())
	}

	registerBridgeTestPlugin(mgr, "ReadOnlySubPlug", "tok-ro", []string{pluginsdk.PermSubscribeRead}, []string{pluginsdk.PermSubscribeRead})
	registerBridgeTestPlugin(mgr, "PendingWritePlug", "tok-pending", []string{pluginsdk.PermSubscribeWrite}, nil)
	registerBridgeTestPlugin(mgr, "SubAssistPlug", "tok-rw", []string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite}, []string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite})

	sockDir, err := os.MkdirTemp("/tmp", "mp392-*")
	if err != nil {
		t.Fatalf("mkdir short sock dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: mgr.buildHostBridgeHandler()}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		_ = srv.Close()
		_ = ln.Close()
	}()

	ctx := context.Background()

	// 3. 无效令牌 -> 401/ErrForbidden；无 subscribe:write 或待授权 -> 403/ErrForbidden
	badClient := pluginsdk.NewHostClient(sockPath, "invalid-token")
	if _, err := badClient.RefreshSubscribeProgress(ctx, 10); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("无效 token 应返回 ErrForbidden，实际=%v", err)
	}

	roClient := pluginsdk.NewHostClient(sockPath, "tok-ro")
	if _, err := roClient.RefreshSubscribeProgress(ctx, 10); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("无 subscribe:write 权限调用 refresh-progress 应返回 403，实际=%v", err)
	}
	if _, err := roClient.BackfillSubscribeEpisodes(ctx, pluginsdk.BackfillSubscribeEpisodesRequest{SubscribeID: 10, Episodes: []int{1}}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("无 subscribe:write 权限调用 backfill-episodes 应返回 403，实际=%v", err)
	}
	if _, err := roClient.MutateSubscribeBestVersion(ctx, pluginsdk.MutateSubscribeBestVersionRequest{SubscribeID: 10, Action: pluginsdk.SubscribeBestVersionActionMarkSatisfied}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("无 subscribe:write 权限调用 best-version 应返回 403，实际=%v", err)
	}

	pendingClient := pluginsdk.NewHostClient(sockPath, "tok-pending")
	if _, err := pendingClient.MutateSubscribeBestVersion(ctx, pluginsdk.MutateSubscribeBestVersionRequest{SubscribeID: 10, Action: pluginsdk.SubscribeBestVersionActionRollback}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("未获用户授权 subscribe:write 应返回 403，实际=%v", err)
	}

	// 4. 合法授权客户端通过 HostClient 调用全套高层受控 mutation 与能力探测
	rwClient := pluginsdk.NewHostClient(sockPath, "tok-rw")
	caps, err := rwClient.GetHostCapabilities(ctx)
	if err != nil || !caps.HasFeature(pluginsdk.HostFeatureSubscribeMutation) {
		t.Fatalf("capabilities 探测应包含 subscribe.mutation.v1: caps=%+v err=%v", caps, err)
	}

	refRes, err := rwClient.RefreshSubscribeProgress(ctx, 42)
	if err != nil || refRes == nil || !refRes.Success || refRes.Subscribe == nil || refRes.Subscribe.ID != 42 {
		t.Fatalf("RefreshSubscribeProgress 失败: res=%+v err=%v", refRes, err)
	}
	bfRes, err := rwClient.BackfillSubscribeEpisodes(ctx, pluginsdk.BackfillSubscribeEpisodesRequest{
		SubscribeID:       42,
		Episodes:          []int{1, 2},
		MarkBestSatisfied: true,
	})
	if err != nil || bfRes == nil || !bfRes.Success || !bfRes.Subscribe.BestVersionSatisfied {
		t.Fatalf("BackfillSubscribeEpisodes 失败: res=%+v err=%v", bfRes, err)
	}
	bvRes, err := rwClient.MutateSubscribeBestVersion(ctx, pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID:       42,
		Action:            pluginsdk.SubscribeBestVersionActionMarkSatisfied,
		Episodes:          []int{1, 2},
		ArchiveIfComplete: true,
	})
	if err != nil || bvRes == nil || !bvRes.Archived || !bvRes.Subscribe.BestVersionSatisfied {
		t.Fatalf("MutateSubscribeBestVersion 失败: res=%+v err=%v", bvRes, err)
	}

	// 验证网关拿到了真实调用方 plugin_id，且审计日志记录了 plugin_id 与操作动作
	gw.mu.Lock()
	gotPID := gw.lastPluginID
	gw.mu.Unlock()
	if gotPID != "SubAssistPlug" {
		t.Fatalf("网关收到的 pluginID 应为 SubAssistPlug，实际=%q", gotPID)
	}
	var seenActions []string
	for _, entry := range logSink.snapshot() {
		if entry.Scope == "plugin:SubAssistPlug" && entry.Level == "INFO" {
			if pid, _ := entry.Fields["plugin_id"].(string); pid == "SubAssistPlug" {
				if act, _ := entry.Fields["action"].(string); act != "" {
					seenActions = append(seenActions, act)
				}
			}
		}
	}
	for _, want := range []string{"refresh_progress", "backfill_episodes", "mark_satisfied"} {
		if !slices.Contains(seenActions, want) {
			t.Fatalf("审计日志缺少 action=%q，已记录=%v", want, seenActions)
		}
	}

	// 5. 非法参数与 404 错误码映射
	if _, err := rwClient.RefreshSubscribeProgress(ctx, 0); err == nil || !strings.Contains(err.Error(), "(400)") {
		t.Fatalf("subscribe_id=0 应返回 400，实际=%v", err)
	}
	if _, err := rwClient.MutateSubscribeBestVersion(ctx, pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: 42,
		Action:      "raw_override",
	}); err == nil || !strings.Contains(err.Error(), "(400)") {
		t.Fatalf("非法 action 应返回 400，实际=%v", err)
	}

	gw.refreshFn = func(context.Context, string, pluginsdk.RefreshSubscribeProgressRequest) (*pluginsdk.SubscribeMutationResponse, error) {
		return nil, fmt.Errorf("%w: 订阅 #4040 不存在", ErrSubscribeNotFound)
	}
	if _, err := rwClient.RefreshSubscribeProgress(ctx, 4040); err == nil || !strings.Contains(err.Error(), "(404)") {
		t.Fatalf("ErrSubscribeNotFound 应映射为 404，实际=%v", err)
	}
}
