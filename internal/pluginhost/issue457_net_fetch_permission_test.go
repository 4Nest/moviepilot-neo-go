package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type recordingNetFetchGateway struct {
	mu       sync.Mutex
	calls    []pluginsdk.NetFetchRequest
	response *pluginsdk.NetFetchResponse
	err      error
}

func (g *recordingNetFetchGateway) NetFetch(_ context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, req)
	if g.err != nil {
		return nil, g.err
	}
	if g.response != nil {
		return g.response, nil
	}
	return &pluginsdk.NetFetchResponse{
		StatusCode:  http.StatusOK,
		ContentType: "application/json",
		Headers:     map[string]string{"X-Gateway": "ok"},
		Body:        `{"delivered":true}`,
	}, nil
}

func (g *recordingNetFetchGateway) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.calls)
}

func (g *recordingNetFetchGateway) lastCall() pluginsdk.NetFetchRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls[len(g.calls)-1]
}

type stubMetadataGW struct{}

func (stubMetadataGW) GetTMDB(context.Context, string, int, string) (*pluginsdk.TMDBMetadataResponse, error) {
	return &pluginsdk.TMDBMetadataResponse{TMDBID: 1, Title: "Sample"}, nil
}

func TestIssue457NetFetchPermissionHardCutover(t *testing.T) {
	domain.SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { domain.SetAllowedPrivateRangesResolver(nil) })
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")

	gw := &recordingNetFetchGateway{}
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  filepath.Join(tmpDir, "config"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{
		NetFetch: gw,
		Metadata: stubMetadataGW{},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	// 注册 3 类插件夹具：
	// 1) 仅声明并获授 metadata:read（旧口径，硬切后调用 /host/v1/net/fetch 必须返回 403）
	registerBridgeTestPlugin(mgr, "MetaOnlyPlug", "tok-meta-only",
		[]string{pluginsdk.PermMetadataRead},
		[]string{pluginsdk.PermMetadataRead},
	)
	// 2) 声明了 net:fetch 但尚未获用户授权（仅授权 metadata:read）
	registerBridgeTestPlugin(mgr, "PendingNetPlug", "tok-net-pending",
		[]string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch},
		[]string{pluginsdk.PermMetadataRead},
	)
	// 3) 仅声明并获授 net:fetch（不具备 metadata:read）
	registerBridgeTestPlugin(mgr, "NetOnlyPlug", "tok-net-only",
		[]string{pluginsdk.PermNetFetch},
		[]string{pluginsdk.PermNetFetch},
	)

	handler := mgr.buildHostBridgeHandler()

	// 同时通过 UDS HostClient 做端到端调用验证
	sockDir, err := os.MkdirTemp("/tmp", "mp457-*")
	if err != nil {
		t.Fatalf("mkdirtemp failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix failed: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		_ = srv.Close()
		_ = ln.Close()
	}()

	ctx := context.Background()

	t.Run("metadata_read_only_rejected_with_403", func(t *testing.T) {
		before := gw.callCount()

		// 1) 直接 HTTP 断言状态码 403 与拒绝原因头
		req := httptest.NewRequest(http.MethodPost, "/host/v1/net/fetch", strings.NewReader(`{"method":"POST","url":"https://1.1.1.1/hook"}`))
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-meta-only")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("仅授权 metadata:read 调用 /host/v1/net/fetch 应返回 403，实际=%d body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(pluginsdk.HeaderHostRejectReason); got != pluginsdk.HostRejectReasonAuth {
			t.Fatalf("鉴权拒绝头应为 %q，实际=%q", pluginsdk.HostRejectReasonAuth, got)
		}
		if !strings.Contains(rec.Body.String(), pluginsdk.PermNetFetch) {
			t.Fatalf("403 提示应指出缺失 %q 权限，实际=%s", pluginsdk.PermNetFetch, rec.Body.String())
		}

		// 2) HostClient 调用断言返回 ErrForbidden 且非 ErrPolicyBlocked
		metaCli := pluginsdk.NewHostClient(sockPath, "tok-meta-only")
		_, err := metaCli.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodPost,
			URL:    "https://1.1.1.1/hook",
			Body:   `{"ping":1}`,
		})
		if !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("仅授权 metadata:read 调用 NetFetch 应返回 ErrForbidden，实际=%v", err)
		}
		if errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("缺少 net:fetch 属于鉴权拒绝，不应命中 ErrPolicyBlocked，实际=%v", err)
		}
		if gw.callCount() != before {
			t.Fatalf("被鉴权拦截的请求绝不应触达 NetFetchGateway，调用次数增量=%d", gw.callCount()-before)
		}
	})

	t.Run("declared_net_fetch_without_grant_rejected_with_403", func(t *testing.T) {
		before := gw.callCount()
		pendingCli := pluginsdk.NewHostClient(sockPath, "tok-net-pending")
		_, err := pendingCli.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodGet,
			URL:    "https://1.1.1.1/ping",
		})
		if !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("已声明但未获用户授权 net:fetch 应返回 ErrForbidden，实际=%v", err)
		}
		if errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("未获授权不应误报为 ErrPolicyBlocked，实际=%v", err)
		}
		if !strings.Contains(err.Error(), pluginsdk.PermNetFetch) {
			t.Fatalf("错误信息应包含 %q，实际=%v", pluginsdk.PermNetFetch, err)
		}
		if gw.callCount() != before {
			t.Fatalf("未获用户授权时绝不应触达 NetFetchGateway")
		}
	})

	t.Run("net_fetch_granted_allowed_and_ssrf_still_enforced", func(t *testing.T) {
		netCli := pluginsdk.NewHostClient(sockPath, "tok-net-only")

		// 1) 公网地址放行并完整透传方法、自定义请求头与请求体
		resp, err := netCli.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodPost,
			URL:    "https://1.1.1.1/notify",
			Headers: map[string]string{
				"Content-Type":  "application/json",
				"X-Custom-Mode": "push",
			},
			Body:     `{"title":"hello","msg":"world"}`,
			UseProxy: true,
		})
		if err != nil {
			t.Fatalf("已授权 net:fetch 调用公网地址应放行，实际 err=%v", err)
		}
		if resp.StatusCode != http.StatusOK || resp.Body != `{"delivered":true}` {
			t.Fatalf("网关响应异常: %+v", resp)
		}
		gotReq := gw.lastCall()
		if gotReq.Method != http.MethodPost || gotReq.URL != "https://1.1.1.1/notify" || gotReq.Headers["X-Custom-Mode"] != "push" || gotReq.Body != `{"title":"hello","msg":"world"}` {
			t.Fatalf("透传给 NetFetchGateway 的请求参数不符: %+v", gotReq)
		}

		// 2) SSRF 守卫对回环、私网、云元数据地址依旧严格生效
		beforeSSRF := gw.callCount()
		ssrfTargets := []string{
			"http://127.0.0.1:8080/internal",
			"http://localhost:3000/secret",
			"http://10.0.0.1/admin",
			"http://172.16.0.1/admin",
			"http://169.254.169.254/latest/meta-data/",
			"http://[::1]/",
		}
		for _, target := range ssrfTargets {
			_, err := netCli.NetFetch(ctx, pluginsdk.NetFetchRequest{
				Method: http.MethodGet,
				URL:    target,
			})
			if !errors.Is(err, pluginsdk.ErrPolicyBlocked) || !errors.Is(err, pluginsdk.ErrForbidden) {
				t.Fatalf("授权 net:fetch 访问受限地址 %q 应命中 ErrPolicyBlocked，实际=%v", target, err)
			}
		}
		if gw.callCount() != beforeSSRF {
			t.Fatalf("命中 SSRF 守卫的请求绝不应触达 NetFetchGateway")
		}

		// 3) 反向边界：仅授权 net:fetch 不能绕过访问 /host/v1/metadata/tmdb/*
		metaReq := httptest.NewRequest(http.MethodGet, "/host/v1/metadata/tmdb/movie/1", nil)
		metaReq.Header.Set(pluginsdk.HeaderPluginToken, "tok-net-only")
		metaRec := httptest.NewRecorder()
		handler.ServeHTTP(metaRec, metaReq)
		if metaRec.Code != http.StatusForbidden {
			t.Fatalf("仅授权 net:fetch 调用元数据接口应返回 403，实际=%d body=%s", metaRec.Code, metaRec.Body.String())
		}

		// 4) 能力探测端点如实回传 net.fetch.v1 与已授权权限列表 [net:fetch]
		caps, err := netCli.GetHostCapabilities(ctx)
		if err != nil {
			t.Fatalf("GetHostCapabilities 失败: %v", err)
		}
		if !caps.HasFeature(pluginsdk.HostFeatureNetFetch) {
			t.Fatalf("HostCapabilities 应声明 %q，实际=%v", pluginsdk.HostFeatureNetFetch, caps.Features)
		}
		if !slices.Equal(caps.GrantedPermissions, []string{pluginsdk.PermNetFetch}) {
			t.Fatalf("HostCapabilities.GrantedPermissions 应仅含 [%s]，实际=%v", pluginsdk.PermNetFetch, caps.GrantedPermissions)
		}
	})
}

func TestIssue457NetFetchPermissionCatalogConsistency(t *testing.T) {
	// 1. SDK 风险目录与 DescribePermissions（宿主安装/预检目录数据源）一致
	sdkInfo := pluginsdk.DescribePermission(pluginsdk.PermNetFetch)
	if sdkInfo.RiskLevel != pluginsdk.RiskLevelMedium || sdkInfo.HighRisk {
		t.Fatalf("SDK net:fetch 风险定级异常: %+v", sdkInfo)
	}

	catalog := pluginsdk.PermissionRiskCatalog()
	var catalogInfo *pluginsdk.PermissionRiskInfo
	for i := range catalog {
		if catalog[i].Permission == pluginsdk.PermNetFetch {
			catalogInfo = &catalog[i]
			break
		}
	}
	if catalogInfo == nil {
		t.Fatal("SDK PermissionRiskCatalog 缺少 net:fetch")
	}
	if *catalogInfo != sdkInfo {
		t.Fatalf("PermissionRiskCatalog 与 DescribePermission 不一致: catalog=%+v describe=%+v", *catalogInfo, sdkInfo)
	}

	// 2. 宿主 InspectInstall 风格返回的 PermissionRisks 序列化一致性
	risks := pluginsdk.DescribePermissions([]string{pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch})
	rawJSON, err := json.Marshal(risks)
	if err != nil {
		t.Fatalf("Marshal PermissionRisks 失败: %v", err)
	}
	var decoded []pluginsdk.PermissionRiskInfo
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("Unmarshal PermissionRisks 失败: %v", err)
	}
	if len(decoded) != 2 || decoded[0].Permission != pluginsdk.PermMetadataRead || decoded[0].RiskLevel != pluginsdk.RiskLevelLow ||
		decoded[1].Permission != pluginsdk.PermNetFetch || decoded[1].RiskLevel != pluginsdk.RiskLevelMedium || decoded[1].HighRisk {
		t.Fatalf("宿主返回 PermissionRisks 不符合预期: %+v", decoded)
	}

	// 3. 前端权限目录（web/src/api/plugins.ts）与后端 SDK 权限目录保持同步对齐
	webCatalogPath := filepath.Join("..", "..", "web", "src", "api", "plugins.ts")
	rawWeb, err := os.ReadFile(webCatalogPath)
	if err != nil {
		t.Fatalf("读取前端权限目录失败 (%s): %v", webCatalogPath, err)
	}
	webSrc := string(rawWeb)
	if !strings.Contains(webSrc, "'net:fetch': {") {
		t.Fatalf("web/src/api/plugins.ts 缺少 'net:fetch' 目录项")
	}
	if !strings.Contains(webSrc, "name: '"+sdkInfo.Label+"'") {
		t.Fatalf("web/src/api/plugins.ts 的 net:fetch name 未与 SDK Label (%q) 对齐", sdkInfo.Label)
	}
	if !strings.Contains(webSrc, "description: '"+sdkInfo.Description+"'") {
		t.Fatalf("web/src/api/plugins.ts 的 net:fetch description 未与 SDK Description (%q) 对齐", sdkInfo.Description)
	}
}
