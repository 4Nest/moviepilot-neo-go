package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubNetFetchErrGateway struct {
	fn func(ctx context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error)
}

func (g *stubNetFetchErrGateway) NetFetch(ctx context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
	return g.fn(ctx, req)
}

func TestIssue486NetFetchBridgeResponseTooLarge(t *testing.T) {
	domain.SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { domain.SetAllowedPrivateRangesResolver(nil) })
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")

	gw := &stubNetFetchErrGateway{}
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  filepath.Join(tmpDir, "config"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{
		NetFetch: gw,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	registerBridgeTestPlugin(mgr, "NetLimitPlug", "tok-net-limit",
		[]string{pluginsdk.PermNetFetch},
		[]string{pluginsdk.PermNetFetch},
	)

	handler := mgr.buildHostBridgeHandler()

	sockDir, err := os.MkdirTemp("", "mp486-*")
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

	cli := pluginsdk.NewHostClient(sockPath, "tok-net-limit")
	ctx := context.Background()

	t.Run("response_too_large_returns_structured_502_and_sdk_sentinel", func(t *testing.T) {
		gw.fn = func(_ context.Context, _ pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
			return nil, fmt.Errorf("外网响应体超过最大限制 (8 MiB): %w", pluginsdk.ErrResponseTooLarge)
		}

		// 1) HTTP 响应契约校验：502 + code="response_too_large"
		req := httptest.NewRequest(http.MethodPost, "/host/v1/net/fetch", strings.NewReader(`{"method":"GET","url":"https://1.1.1.1/large"}`))
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-net-limit")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("超限响应应返回 HTTP 502，实际=%d body=%s", rec.Code, rec.Body.String())
		}
		var apiResp pluginsdk.APIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &apiResp); err != nil {
			t.Fatalf("解析结构化错误响应失败: %v body=%s", err, rec.Body.String())
		}
		if apiResp.Success || apiResp.Code != pluginsdk.HostErrorCodeResponseTooLarge {
			t.Fatalf("期望 success=false 且 code=%q，实际=%+v", pluginsdk.HostErrorCodeResponseTooLarge, apiResp)
		}

		// 2) HostClient 端到端校验：errors.Is(err, ErrResponseTooLarge) 成立
		resp, err := cli.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodGet,
			URL:    "https://1.1.1.1/large",
		})
		if err == nil || resp != nil {
			t.Fatalf("期望返回超限错误，实际 resp=%+v err=%v", resp, err)
		}
		if !errors.Is(err, pluginsdk.ErrResponseTooLarge) || !pluginsdk.IsResponseTooLarge(err) {
			t.Fatalf("期望匹配 ErrResponseTooLarge / IsResponseTooLarge，实际=%v", err)
		}
		if !pluginsdk.IsHostStatus(err, http.StatusBadGateway) {
			t.Fatalf("期望保留 502 状态码供 IsHostStatus 识别，实际=%v", err)
		}
		if pluginsdk.IsUnsupportedCapability(err) || pluginsdk.IsRateLimited(err) || errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("超限错误不应误命中其他错误类别: %v", err)
		}
	})

	t.Run("plain_upstream_502_does_not_match_response_too_large", func(t *testing.T) {
		gw.fn = func(_ context.Context, _ pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
			return nil, errors.New("dial tcp: i/o timeout")
		}

		req := httptest.NewRequest(http.MethodPost, "/host/v1/net/fetch", strings.NewReader(`{"method":"GET","url":"https://1.1.1.1/fail"}`))
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-net-limit")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("普通上游错误应返回 HTTP 502，实际=%d", rec.Code)
		}
		var apiResp pluginsdk.APIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &apiResp); err != nil {
			t.Fatalf("解析错误响应失败: %v", err)
		}
		if apiResp.Code == pluginsdk.HostErrorCodeResponseTooLarge {
			t.Fatalf("普通上游失败绝不应标记 code=%q: %+v", pluginsdk.HostErrorCodeResponseTooLarge, apiResp)
		}

		_, err := cli.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodGet,
			URL:    "https://1.1.1.1/fail",
		})
		if err == nil {
			t.Fatal("期望普通上游错误返回非 nil 错误")
		}
		if errors.Is(err, pluginsdk.ErrResponseTooLarge) || pluginsdk.IsResponseTooLarge(err) {
			t.Fatalf("普通上游失败不应误命中 ErrResponseTooLarge: %v", err)
		}
		if !pluginsdk.IsHostStatus(err, http.StatusBadGateway) {
			t.Fatalf("期望 IsHostStatus(err, 502)=true，实际=%v", err)
		}
	})
}
