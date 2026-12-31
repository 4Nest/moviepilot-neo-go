package pluginhost

import (
	"context"
	"encoding/json"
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

func boolPtr614(v bool) *bool { return &v }

func TestIssue614_NetFetchSanitizers(t *testing.T) {
	t.Run("sanitize_set_cookies_guardrails", func(t *testing.T) {
		in := []string{
			"",
			"   ",
			"bad=cr\rvalue; Path=/",
			"bad=lf\nvalue; Path=/",
			"bad=crlf\r\nX-Injected: 1",
			"bad=nul\x00value",
			"bad=del\x7fvalue",
			"bad=tab\tvalue",
			"too_big=" + strings.Repeat("z", pluginsdk.MaxNetFetchSetCookieBytes),
			"  sid=ok_1; Expires=Wed, 21 Oct 2026 07:28:00 GMT; Path=/; HttpOnly  ",
			"cf=ok_2; SameSite=Lax; Path=/",
		}
		got := SanitizeNetFetchSetCookies(in)
		want := []string{
			"sid=ok_1; Expires=Wed, 21 Oct 2026 07:28:00 GMT; Path=/; HttpOnly",
			"cf=ok_2; SameSite=Lax; Path=/",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("SanitizeNetFetchSetCookies = %#v, want %#v", got, want)
		}

		// 验证条数上限 64
		many := make([]string, 0, pluginsdk.MaxNetFetchSetCookies+20)
		for i := 0; i < pluginsdk.MaxNetFetchSetCookies+20; i++ {
			many = append(many, "c=v")
		}
		if capped := SanitizeNetFetchSetCookies(many); len(capped) != pluginsdk.MaxNetFetchSetCookies {
			t.Fatalf("capped len = %d, want %d", len(capped), pluginsdk.MaxNetFetchSetCookies)
		}

		if empty := SanitizeNetFetchSetCookies([]string{"\r\n", "  "}); empty != nil {
			t.Fatalf("expected nil slice when all entries filtered, got %#v", empty)
		}
	})

	t.Run("sanitize_location_guardrails", func(t *testing.T) {
		cases := []struct {
			name string
			in   string
			want string
		}{
			{name: "empty", in: "", want: ""},
			{name: "spaces_only", in: "   ", want: ""},
			{name: "relative_path", in: " /login?next=%2Fhome ", want: "/login?next=%2Fhome"},
			{name: "relative_with_at_in_path", in: "/users/alice@example.com", want: "/users/alice@example.com"},
			{name: "https_url", in: "https://example.com/api/v1?a=1&b=2#top", want: "https://example.com/api/v1?a=1&b=2#top"},
			{name: "strip_user_pass", in: "https://alice:secret@example.com/login?next=1", want: "https://example.com/login?next=1"},
			{name: "strip_user_only", in: "https://alice@example.com/login", want: "https://example.com/login"},
			{name: "strip_proto_rel_userinfo", in: "//alice:secret@example.com/login", want: "//example.com/login"},
			{name: "reject_crlf", in: "https://example.com/login\r\nX-Evil: 1", want: ""},
			{name: "reject_cr", in: "https://example.com/login\r", want: ""},
			{name: "reject_lf", in: "\n/login", want: ""},
			{name: "reject_nul", in: "/login\x00evil", want: ""},
			{name: "reject_del", in: "/login\x7fevil", want: ""},
			{name: "reject_javascript", in: "javascript:alert(1)", want: ""},
			{name: "reject_file", in: "file:///etc/hosts", want: ""},
			{name: "reject_opaque_http", in: "https:user:pass@example.com/path", want: ""},
			{name: "reject_empty_host_http", in: "https:///path", want: ""},
			{name: "reject_oversized", in: "https://example.com/" + strings.Repeat("a", pluginsdk.MaxNetFetchLocationBytes), want: ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := SanitizeNetFetchLocation(tc.in); got != tc.want {
					t.Fatalf("SanitizeNetFetchLocation(%q) = %q, want %q", tc.in, got, tc.want)
				}
			})
		}
	})
}

func TestIssue614_NetFetchFeaturesAdvertised(t *testing.T) {
	wantFeatures := []string{
		pluginsdk.HostFeatureNetFetchCookies,
		pluginsdk.HostFeatureNetFetchRedirectLocation,
	}

	t.Run("unwired_netfetch_omits_new_features", func(t *testing.T) {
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

	t.Run("wired_netfetch_advertises_new_features_in_hostfeatures_and_capabilities", func(t *testing.T) {
		tmpDir := t.TempDir()
		mgr, err := NewManager(Config{
			PluginsDir:  filepath.Join(tmpDir, "plugins"),
			ConfigDir:   filepath.Join(tmpDir, "config"),
			RunDir:      filepath.Join(tmpDir, "run"),
			CoreVersion: "v1.0.20",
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

		registerBridgeTestPlugin(mgr, "Net614CapPlug", "tok-net-614-cap",
			[]string{pluginsdk.PermNetFetch},
			[]string{pluginsdk.PermNetFetch},
		)
		handler := mgr.buildHostBridgeHandler()
		req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-net-614-cap")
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

func TestIssue614_NetFetchBridgeEndToEndAndDefenseInDepth(t *testing.T) {
	domain.SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { domain.SetAllowedPrivateRangesResolver(nil) })
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")

	var gotReq pluginsdk.NetFetchRequest
	var nextResp *pluginsdk.NetFetchResponse

	gw := &stubNetFetchErrGateway{
		fn: func(_ context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
			gotReq = req
			return nextResp, nil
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

	registerBridgeTestPlugin(mgr, "Net614Plug", "tok-net-614",
		[]string{pluginsdk.PermNetFetch},
		[]string{pluginsdk.PermNetFetch},
	)

	handler := mgr.buildHostBridgeHandler()
	sockDir, err := os.MkdirTemp("", "mp614-*")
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

	cli := pluginsdk.NewHostClient(sockPath, "tok-net-614")
	ctx := context.Background()

	t.Run("opt_in_cookies_and_no_redirect_302_location_sanitized_end_to_end", func(t *testing.T) {
		nextResp = &pluginsdk.NetFetchResponse{
			StatusCode:  http.StatusFound,
			ContentType: "text/plain",
			Headers: map[string]string{
				"Content-Type":        "text/plain",
				"X-Request-Id":        "req-614-e2e",
				"Set-Cookie":          "leaked=in-headers",
				"Authorization":       "Bearer leaked",
				"Proxy-Authorization": "Basic leaked",
				"Location":            "https://example.com/leaked-in-headers",
			},
			SetCookies: []string{
				"sid=val1; Expires=Wed, 21 Oct 2026 07:28:00 GMT; Path=/; HttpOnly",
				"bad=val\r\nInjected: 1",
				"cf=val2; Path=/; SameSite=Lax",
			},
			Location: "https://user:pass@example.com/login?from=check",
			Body:     "found",
		}

		resp, err := cli.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method:                 http.MethodGet,
			URL:                    "https://1.1.1.1/check",
			FollowRedirects:        boolPtr614(false),
			IncludeResponseCookies: true,
		})
		if err != nil {
			t.Fatalf("NetFetch failed: %v", err)
		}
		if !gotReq.IncludeResponseCookies || gotReq.ShouldFollowRedirects() {
			t.Fatalf("unexpected forwarded request flags: %+v", gotReq)
		}
		wantCookies := []string{
			"sid=val1; Expires=Wed, 21 Oct 2026 07:28:00 GMT; Path=/; HttpOnly",
			"cf=val2; Path=/; SameSite=Lax",
		}
		if !slices.Equal(resp.SetCookies, wantCookies) {
			t.Fatalf("resp.SetCookies = %#v, want %#v", resp.SetCookies, wantCookies)
		}
		if resp.Location != "https://example.com/login?from=check" {
			t.Fatalf("resp.Location = %q, want stripped userinfo URL", resp.Location)
		}
		for _, forbidden := range []string{"Set-Cookie", "Authorization", "Proxy-Authorization", "Location"} {
			if _, exists := resp.Headers[forbidden]; exists {
				t.Fatalf("bridge must strip forbidden header %q: %+v", forbidden, resp.Headers)
			}
		}
		if resp.Headers["X-Request-Id"] != "req-614-e2e" {
			t.Fatalf("expected X-Request-Id preserved, got %+v", resp.Headers)
		}
	})

	t.Run("bridge_strips_set_cookies_when_not_opted_in_and_location_when_following_or_non_3xx", func(t *testing.T) {
		// 1) 未 opt-in + 默认跟随重定向
		nextResp = &pluginsdk.NetFetchResponse{
			StatusCode: http.StatusFound,
			SetCookies: []string{"sid=must-not-leak"},
			Location:   "https://example.com/must-not-leak",
			Body:       "body",
		}
		resp, err := cli.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodGet,
			URL:    "https://1.1.1.1/default",
		})
		if err != nil {
			t.Fatalf("NetFetch default failed: %v", err)
		}
		if len(resp.SetCookies) != 0 {
			t.Fatalf("bridge must strip SetCookies when IncludeResponseCookies=false, got %#v", resp.SetCookies)
		}
		if resp.Location != "" {
			t.Fatalf("bridge must strip Location when FollowRedirects is default/true, got %q", resp.Location)
		}

		// 2) 禁跟随但状态码为 200 OK
		nextResp = &pluginsdk.NetFetchResponse{
			StatusCode: http.StatusOK,
			Location:   "https://example.com/non-3xx-leak",
			Body:       "ok",
		}
		resp, err = cli.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method:          http.MethodGet,
			URL:             "https://1.1.1.1/ok",
			FollowRedirects: boolPtr614(false),
		})
		if err != nil {
			t.Fatalf("NetFetch 200 failed: %v", err)
		}
		if resp.Location != "" {
			t.Fatalf("bridge must strip Location for non-3xx status, got %q", resp.Location)
		}
	})
}
