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
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func boolPtr539(v bool) *bool { return &v }

func TestIssue539_NetFetchFeaturesAdvertised(t *testing.T) {
	wantFeatures := []string{
		pluginsdk.HostFeatureNetFetch,
		pluginsdk.HostFeatureNetFetchPut,
		pluginsdk.HostFeatureNetFetchNoRedirect,
		pluginsdk.HostFeatureNetFetchResponseHeaders,
	}

	t.Run("unwired_netfetch_omits_all_netfetch_features", func(t *testing.T) {
		tmpDir := t.TempDir()
		mgr, err := NewManager(Config{
			PluginsDir: filepath.Join(tmpDir, "plugins"),
			ConfigDir:  filepath.Join(tmpDir, "config"),
			RunDir:     filepath.Join(tmpDir, "run"),
		}, Capabilities{})
		if err != nil {
			t.Fatalf("NewManager failed: %v", err)
		}
		defer func() { _ = mgr.Shutdown(context.Background()) }()

		features := mgr.HostFeatures()
		for _, f := range wantFeatures {
			if slices.Contains(features, f) {
				t.Fatalf("unwired NetFetch must not advertise %q, got %v", f, features)
			}
		}
	})

	t.Run("wired_netfetch_advertises_all_features_in_hostfeatures_and_capabilities_endpoint", func(t *testing.T) {
		tmpDir := t.TempDir()
		mgr, err := NewManager(Config{
			PluginsDir:  filepath.Join(tmpDir, "plugins"),
			ConfigDir:   filepath.Join(tmpDir, "config"),
			RunDir:      filepath.Join(tmpDir, "run"),
			CoreVersion: "v1.0.9",
		}, Capabilities{
			NetFetch: &stubNetFetchErrGateway{
				fn: func(_ context.Context, _ pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
					return &pluginsdk.NetFetchResponse{StatusCode: http.StatusOK}, nil
				},
			},
		})
		if err != nil {
			t.Fatalf("NewManager failed: %v", err)
		}
		defer func() { _ = mgr.Shutdown(context.Background()) }()

		features := mgr.HostFeatures()
		for _, f := range wantFeatures {
			if !slices.Contains(features, f) {
				t.Fatalf("HostFeatures missing %q, got %v", f, features)
			}
		}

		registerBridgeTestPlugin(mgr, "NetCapPlug", "tok-net-cap",
			[]string{pluginsdk.PermNetFetch},
			[]string{pluginsdk.PermNetFetch},
		)
		handler := mgr.buildHostBridgeHandler()
		req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-net-cap")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from /host/v1/capabilities, got %d: %s", rec.Code, rec.Body.String())
		}
		var out pluginsdk.HostCapabilitiesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode capabilities failed: %v", err)
		}
		for _, f := range wantFeatures {
			if !out.HasFeature(f) {
				t.Fatalf("capabilities endpoint missing %q, got %v", f, out.Features)
			}
		}
	})
}

func TestIssue539_NetFetchBridgePutNoRedirectAndGuards(t *testing.T) {
	domain.SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { domain.SetAllowedPrivateRangesResolver(nil) })
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")

	var called int
	var gotReq pluginsdk.NetFetchRequest
	gw := &stubNetFetchErrGateway{
		fn: func(_ context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
			called++
			gotReq = req
			return &pluginsdk.NetFetchResponse{
				StatusCode:  http.StatusTemporaryRedirect,
				ContentType: "application/json",
				Headers: map[string]string{
					"Content-Type": "application/json",
					"X-Request-Id": "req-bridge-01",
					"X-Trace-Id":   "trace-bridge-02",
					"CF-Ray":       "8888xyz-NRT",
				},
				Body: `{"code":"redirect_held"}`,
			}, nil
		},
	}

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

	registerBridgeTestPlugin(mgr, "NetPutPlug", "tok-net-put",
		[]string{pluginsdk.PermNetFetch},
		[]string{pluginsdk.PermNetFetch},
	)
	registerBridgeTestPlugin(mgr, "NoPermPlug", "tok-no-perm",
		[]string{pluginsdk.PermKVRead},
		[]string{pluginsdk.PermKVRead},
	)

	handler := mgr.buildHostBridgeHandler()
	sockDir, err := os.MkdirTemp("", "mp539-*")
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

	cli := pluginsdk.NewHostClient(sockPath, "tok-net-put")
	noPermCli := pluginsdk.NewHostClient(sockPath, "tok-no-perm")
	ctx := context.Background()

	t.Run("put_and_follow_redirects_false_forwarded_end_to_end", func(t *testing.T) {
		called = 0
		resp, err := cli.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method:          http.MethodPut,
			URL:             "https://1.1.1.1/api/v1/resource",
			Headers:         map[string]string{"Content-Type": "application/json", "X-Custom": "v1"},
			Body:            `{"enabled":true}`,
			FollowRedirects: boolPtr539(false),
		})
		if err != nil {
			t.Fatalf("PUT NetFetch failed: %v", err)
		}
		if called != 1 {
			t.Fatalf("expected gateway called once, got %d", called)
		}
		if gotReq.Method != http.MethodPut || gotReq.Body != `{"enabled":true}` || gotReq.Headers["X-Custom"] != "v1" {
			t.Fatalf("unexpected forwarded request: %+v", gotReq)
		}
		if gotReq.FollowRedirects == nil || *gotReq.FollowRedirects {
			t.Fatalf("expected FollowRedirects=false forwarded, got %v", gotReq.FollowRedirects)
		}
		if resp.StatusCode != http.StatusTemporaryRedirect || resp.Body != `{"code":"redirect_held"}` {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if resp.Headers["X-Request-Id"] != "req-bridge-01" || resp.Headers["X-Trace-Id"] != "trace-bridge-02" || resp.Headers["CF-Ray"] != "8888xyz-NRT" {
			t.Fatalf("unexpected diagnostic headers: %+v", resp.Headers)
		}
	})

	t.Run("put_requires_net_fetch_permission", func(t *testing.T) {
		called = 0
		_, err := noPermCli.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodPut,
			URL:    "https://1.1.1.1/api/v1/resource",
			Body:   `{}`,
		})
		if !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("expected ErrForbidden without net:fetch permission, got %v", err)
		}
		if called != 0 {
			t.Fatalf("gateway must not be called when unauthorized, called=%d", called)
		}
	})

	t.Run("put_reuses_ssrf_policy_guard", func(t *testing.T) {
		called = 0
		_, err := cli.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodPut,
			URL:    "http://10.0.0.1/internal",
			Body:   `{"x":1}`,
		})
		if !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("expected ErrPolicyBlocked for private IP PUT, got %v", err)
		}
		if called != 0 {
			t.Fatalf("gateway must not be called when SSRF blocks PUT, called=%d", called)
		}
	})

	t.Run("put_reuses_1MiB_bridge_request_body_limit", func(t *testing.T) {
		called = 0
		oversized := `{"method":"PUT","url":"https://1.1.1.1/upload","body":"` + strings.Repeat("x", (1<<20)+1024) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/host/v1/net/fetch", strings.NewReader(oversized))
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-net-put")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 when PUT payload exceeds 1 MiB bridge limit, got %d: %s", rec.Code, rec.Body.String())
		}
		if called != 0 {
			t.Fatalf("gateway must not be called for oversized request, called=%d", called)
		}
	})
}
