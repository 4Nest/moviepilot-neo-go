package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue436StubRollbackGW struct {
	issue392StubSubscribeMutationGW
	mu           sync.Mutex
	lastPluginID string
	lastReq      pluginsdk.RollbackSubscribeEpisodesRequest
	rollbackFn   func(ctx context.Context, pluginID string, req pluginsdk.RollbackSubscribeEpisodesRequest) (*pluginsdk.RollbackSubscribeEpisodesResponse, error)
}

func (g *issue436StubRollbackGW) RollbackSubscribeEpisodes(
	ctx context.Context,
	pluginID string,
	req pluginsdk.RollbackSubscribeEpisodesRequest,
) (*pluginsdk.RollbackSubscribeEpisodesResponse, error) {
	g.mu.Lock()
	g.lastPluginID = pluginID
	g.lastReq = req
	g.mu.Unlock()
	if g.rollbackFn != nil {
		return g.rollbackFn(ctx, pluginID, req)
	}
	lack := len(req.Episodes)
	return &pluginsdk.RollbackSubscribeEpisodesResponse{
		Success:         true,
		Message:         "已受控回退订阅已完成集数",
		Changed:         true,
		RemovedEpisodes: append([]int(nil), req.Episodes...),
		Subscribe: &pluginsdk.SubscribeItem{
			ID:                   req.SubscribeID,
			Name:                 "Sample Show",
			State:                "R",
			LackEpisode:          &lack,
			CompletedEpisodes:    []int{1},
			BestVersionSatisfied: false,
		},
	}, nil
}

func (g *issue436StubRollbackGW) GetSubscribe(context.Context, int64) (*pluginsdk.SubscribeItem, error) {
	return &pluginsdk.SubscribeItem{ID: 42, Name: "Sample Show"}, nil
}
func (g *issue436StubRollbackGW) CreateSubscribe(context.Context, string, pluginsdk.CreateSubscribeRequest) (*pluginsdk.CreateSubscribeResponse, error) {
	return &pluginsdk.CreateSubscribeResponse{Success: true, SubscribeID: 42}, nil
}
func (g *issue436StubRollbackGW) UpdateSubscribe(context.Context, string, int64, pluginsdk.UpdateSubscribeRequest) (*pluginsdk.UpdateSubscribeResponse, error) {
	return &pluginsdk.UpdateSubscribeResponse{Success: true}, nil
}
func (g *issue436StubRollbackGW) ForceSearchSubscribe(context.Context, string, int64) (*pluginsdk.ForceSearchSubscribeResponse, error) {
	return &pluginsdk.ForceSearchSubscribeResponse{Success: true}, nil
}
func (g *issue436StubRollbackGW) GetSubscribeDecisions(context.Context, int64) (*pluginsdk.SubscribeDecisionsResponse, error) {
	return &pluginsdk.SubscribeDecisionsResponse{}, nil
}
func (g *issue436StubRollbackGW) GetDefaultTVSubscribeConfig(context.Context) (*pluginsdk.DefaultTVSubscribeConfigResponse, error) {
	return &pluginsdk.DefaultTVSubscribeConfigResponse{}, nil
}

func TestIssue436HostBridgeRollbackSubscribeEpisodesAuthAuditCapabilitiesAndStrictPUT(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. 仅实现旧 SubscribeMutationGateway（未实现 SubscribeEpisodeRollbackGateway）时，不应宣告 subscribe.rollback_episodes.v1
	mgrLegacy, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Subscribes: &issue392StubSubscribeMutationGW{},
	})
	if err != nil {
		t.Fatalf("NewManager legacy failed: %v", err)
	}
	defer mgrLegacy.Shutdown(context.Background())
	if slices.Contains(mgrLegacy.HostFeatures(), pluginsdk.HostFeatureSubscribeRollbackEpisodes) {
		t.Fatalf("未实现 SubscribeEpisodeRollbackGateway 时不应宣告 %q", pluginsdk.HostFeatureSubscribeRollbackEpisodes)
	}

	// 2. 启动装配 SubscribeEpisodeRollbackGateway 与日志捕获的 UDS Host Bridge
	logSink := &issue392MemLogSink{}
	gw := &issue436StubRollbackGW{}
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Subscribes: gw,
		LogSink:    logSink,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureSubscribeRollbackEpisodes) {
		t.Fatalf("HostFeatures 应宣告 %q，实际=%v", pluginsdk.HostFeatureSubscribeRollbackEpisodes, mgr.HostFeatures())
	}

	registerBridgeTestPlugin(mgr, "ReadOnlyPlug", "tok-ro", []string{pluginsdk.PermSubscribeRead}, []string{pluginsdk.PermSubscribeRead})
	registerBridgeTestPlugin(mgr, "PendingPlug", "tok-pending", []string{pluginsdk.PermSubscribeWrite}, nil)
	registerBridgeTestPlugin(mgr, "RollbackPlug", "tok-rw", []string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite}, []string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite})

	sockDir, err := os.MkdirTemp("/tmp", "mp436-*")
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

	// 3. 权限与令牌拦截：无效 token / 仅 subscribe:read / 待授权 subscribe:write 均应返回 403/ErrForbidden
	badClient := pluginsdk.NewHostClient(sockPath, "invalid-token")
	if _, err := badClient.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: 42,
		Episodes:    []int{2},
	}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("无效 token 应返回 ErrForbidden，实际=%v", err)
	}

	roClient := pluginsdk.NewHostClient(sockPath, "tok-ro")
	if _, err := roClient.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: 42,
		Episodes:    []int{2},
	}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("无 subscribe:write 权限应返回 403/ErrForbidden，实际=%v", err)
	}

	pendingClient := pluginsdk.NewHostClient(sockPath, "tok-pending")
	if _, err := pendingClient.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: 42,
		Episodes:    []int{2},
	}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("待授权 subscribe:write 应返回 403/ErrForbidden，实际=%v", err)
	}

	// 4. 能力探测 + HostClient.RollbackSubscribeEpisodes 端到端往返 + 审计日志校验
	rwClient := pluginsdk.NewHostClient(sockPath, "tok-rw")
	caps, err := rwClient.GetHostCapabilities(ctx)
	if err != nil || !caps.HasFeature(pluginsdk.HostFeatureSubscribeRollbackEpisodes) {
		t.Fatalf("capabilities 应暴露 %q: caps=%+v err=%v", pluginsdk.HostFeatureSubscribeRollbackEpisodes, caps, err)
	}

	res, err := rwClient.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: 42,
		Episodes:    []int{2, 3},
		VersionID:   " v1 ",
	})
	if err != nil || res == nil || !res.Success || !res.Changed || res.Subscribe == nil {
		t.Fatalf("RollbackSubscribeEpisodes 失败: res=%+v err=%v", res, err)
	}
	if !reflect.DeepEqual(res.RemovedEpisodes, []int{2, 3}) {
		t.Fatalf("RemovedEpisodes 不匹配: got=%v want=[2 3]", res.RemovedEpisodes)
	}

	gw.mu.Lock()
	gotPID := gw.lastPluginID
	gotReq := gw.lastReq
	gw.mu.Unlock()
	if gotPID != "RollbackPlug" {
		t.Fatalf("网关收到的 pluginID 应为 RollbackPlug，实际=%q", gotPID)
	}
	if gotReq.VersionID != "v1" {
		t.Fatalf("宿主桥应裁剪 version_id 空白，实际=%q", gotReq.VersionID)
	}

	// 幂等回退 changed=false 往返
	gw.rollbackFn = func(_ context.Context, _ string, req pluginsdk.RollbackSubscribeEpisodesRequest) (*pluginsdk.RollbackSubscribeEpisodesResponse, error) {
		lack := 2
		return &pluginsdk.RollbackSubscribeEpisodesResponse{
			Success: true,
			Message: "目标集数未在已完成列表中，无需回退",
			Changed: false,
			Subscribe: &pluginsdk.SubscribeItem{
				ID:                req.SubscribeID,
				Name:              "Sample Show",
				State:             "R",
				LackEpisode:       &lack,
				CompletedEpisodes: []int{1},
			},
		}, nil
	}
	idemRes, err := rwClient.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: 42,
		Episodes:    []int{2, 3},
	})
	if err != nil || idemRes == nil || !idemRes.Success || idemRes.Changed || len(idemRes.RemovedEpisodes) != 0 {
		t.Fatalf("幂等回退响应不正确: res=%+v err=%v", idemRes, err)
	}

	// 校验宿主审计日志
	foundChangedTrue := false
	foundChangedFalse := false
	for _, entry := range logSink.snapshot() {
		if entry.Scope == "plugin:RollbackPlug" && entry.Level == "INFO" {
			if pid, _ := entry.Fields["plugin_id"].(string); pid == "RollbackPlug" {
				if act, _ := entry.Fields["action"].(string); act == "rollback_episodes" {
					if ch, ok := entry.Fields["changed"].(bool); ok {
						if ch {
							foundChangedTrue = true
						} else {
							foundChangedFalse = true
						}
					}
				}
			}
		}
	}
	if !foundChangedTrue || !foundChangedFalse {
		t.Fatalf("审计日志应记录 rollback_episodes 的 changed=true 与 changed=false: logs=%+v", logSink.snapshot())
	}

	// 5. 参数与错误码映射（400 / 404）
	if _, err := rwClient.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: 0,
		Episodes:    []int{1},
	}); err == nil || !strings.Contains(err.Error(), "(400)") {
		t.Fatalf("subscribe_id=0 应返回 400，实际=%v", err)
	}

	gw.rollbackFn = func(context.Context, string, pluginsdk.RollbackSubscribeEpisodesRequest) (*pluginsdk.RollbackSubscribeEpisodesResponse, error) {
		return nil, fmt.Errorf("%w: 集号越界", ErrSubscribeBadRequest)
	}
	if _, err := rwClient.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: 42,
		Episodes:    []int{999},
	}); err == nil || !strings.Contains(err.Error(), "(400)") {
		t.Fatalf("ErrSubscribeBadRequest 应映射为 400，实际=%v", err)
	}

	gw.rollbackFn = func(context.Context, string, pluginsdk.RollbackSubscribeEpisodesRequest) (*pluginsdk.RollbackSubscribeEpisodesResponse, error) {
		return nil, fmt.Errorf("%w: 订阅 #4040 不存在", ErrSubscribeNotFound)
	}
	if _, err := rwClient.RollbackSubscribeEpisodes(ctx, pluginsdk.RollbackSubscribeEpisodesRequest{
		SubscribeID: 4040,
		Episodes:    []int{1},
	}); err == nil || !strings.Contains(err.Error(), "(404)") {
		t.Fatalf("ErrSubscribeNotFound 应映射为 404，实际=%v", err)
	}

	// 6. 回归确认：PUT /host/v1/subscribes/{id} 写 completed_episodes 仍严格返回 422
	udsClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	putBody := bytes.NewBufferString(`{"completed_episodes":[1]}`)
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://plugin-host/host/v1/subscribes/42", putBody)
	if err != nil {
		t.Fatalf("new PUT request: %v", err)
	}
	putReq.Header.Set("Content-Type", "application/json")
	putReq.Header.Set(pluginsdk.HeaderPluginToken, "tok-rw")
	putResp, err := udsClient.Do(putReq)
	if err != nil {
		t.Fatalf("do PUT request: %v", err)
	}
	defer putResp.Body.Close()
	rawPutBody, _ := io.ReadAll(putResp.Body)
	if putResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("PUT /host/v1/subscribes/{id} 写 completed_episodes 应仍返回 422，实际=%d body=%s", putResp.StatusCode, string(rawPutBody))
	}
	var putErr struct {
		Success        bool     `json:"success"`
		RejectedFields []string `json:"rejected_fields"`
	}
	if err := json.Unmarshal(rawPutBody, &putErr); err != nil {
		t.Fatalf("解析 422 响应失败: %v", err)
	}
	if putErr.Success || !slices.Contains(putErr.RejectedFields, "completed_episodes") {
		t.Fatalf("422 响应应包含 rejected_fields=[completed_episodes]，实际=%+v", putErr)
	}
}
