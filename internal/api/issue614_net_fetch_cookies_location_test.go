package api

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue614_NetFetchOptInSetCookies(t *testing.T) {
	t.Run("default_false_omits_set_cookies_and_keeps_strict_whitelist", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Add("Set-Cookie", "sid=demo1; Expires=Wed, 21 Oct 2026 07:28:00 GMT; Path=/; HttpOnly")
			w.Header().Add("Set-Cookie", "pref=dark; Path=/; SameSite=Lax")
			w.Header().Set("Authorization", "Bearer upstream-secret")
			w.Header().Set("Proxy-Authorization", "Basic dXNlcjpwYXNz")
			w.Header().Set("Location", "https://example.com/ignored")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Request-Id", "req-default-614")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		adapter := &pluginNetFetchAdapter{allowPrivateForTest: true}
		resp, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
			Method: http.MethodGet,
			URL:    srv.URL + "/session",
			Headers: map[string]string{
				"Cookie":        "client_cookie=req_val",
				"Authorization": "Bearer req-token",
			},
		})
		if err != nil {
			t.Fatalf("NetFetch failed: %v", err)
		}
		if len(resp.SetCookies) != 0 || resp.SetCookies != nil {
			t.Fatalf("default IncludeResponseCookies=false must return nil SetCookies, got %#v", resp.SetCookies)
		}
		if resp.Location != "" {
			t.Fatalf("200 OK response must not return Location, got %q", resp.Location)
		}
		for _, forbidden := range []string{"Set-Cookie", "Cookie", "Authorization", "Proxy-Authorization", "Location"} {
			if _, exists := resp.Headers[forbidden]; exists {
				t.Fatalf("forbidden header %q leaked into Headers: %+v", forbidden, resp.Headers)
			}
		}
		if resp.Headers["X-Request-Id"] != "req-default-614" {
			t.Fatalf("expected X-Request-Id preserved, got %+v", resp.Headers)
		}
	})

	t.Run("opt_in_preserves_multiple_cookies_with_comma_expires_and_filters_sensitive_headers", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tcp failed: %v", err)
		}
		defer ln.Close()

		c1 := "sid=demo_session_1; Expires=Wed, 21 Oct 2026 07:28:00 GMT; Path=/; HttpOnly; Secure"
		c2 := "clearance=demo_cf_2; Expires=Thu, 22 Oct 2026 08:00:00 GMT; Path=/; SameSite=Lax"
		c3 := "theme=light; Max-Age=3600; Path=/"

		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			body := `{"renewed":true}`
			rawResp := strings.Join([]string{
				"HTTP/1.1 200 OK",
				"Content-Type: application/json",
				"X-Trace-Id: trace-cookie-614",
				"set-cookie: " + c1,
				"SET-COOKIE: " + c2,
				"Set-Cookie: " + c3,
				"Authorization: Bearer upstream-secret-token",
				"Proxy-Authorization: Basic c2VjcmV0",
				"Cookie: echoed=never",
				fmt.Sprintf("Content-Length: %d", len(body)),
				"Connection: close",
				"",
				body,
			}, "\r\n")
			_, _ = conn.Write([]byte(rawResp))
		}()

		adapter := &pluginNetFetchAdapter{allowPrivateForTest: true}
		resp, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
			Method:                 http.MethodGet,
			URL:                    "http://" + ln.Addr().String() + "/renew",
			IncludeResponseCookies: true,
			Headers: map[string]string{
				"Cookie":        "client_cookie=should_not_be_returned",
				"Authorization": "Bearer client-token",
			},
		})
		if err != nil {
			t.Fatalf("NetFetch opt-in failed: %v", err)
		}
		want := []string{c1, c2, c3}
		if !slices.Equal(resp.SetCookies, want) {
			t.Fatalf("resp.SetCookies = %#v, want %#v", resp.SetCookies, want)
		}
		if resp.Headers["X-Trace-Id"] != "trace-cookie-614" || resp.Headers["Content-Type"] != "application/json" {
			t.Fatalf("expected whitelisted headers intact, got %+v", resp.Headers)
		}
		if len(resp.Headers) != 2 {
			t.Fatalf("expected only 2 whitelisted headers, got %+v", resp.Headers)
		}
		for _, forbidden := range []string{"Set-Cookie", "set-cookie", "Cookie", "Authorization", "Proxy-Authorization"} {
			if _, exists := resp.Headers[forbidden]; exists {
				t.Fatalf("forbidden header %q must not enter Headers: %+v", forbidden, resp.Headers)
			}
		}
		for _, sc := range resp.SetCookies {
			if strings.Contains(sc, "should_not_be_returned") || strings.Contains(sc, "client-token") || strings.Contains(sc, "upstream-secret-token") {
				t.Fatalf("request Cookie/Authorization leaked into SetCookies: %q", sc)
			}
		}
	})

	t.Run("opt_in_enforces_count_size_and_control_char_guardrails", func(t *testing.T) {
		oversizedVal := "big=" + strings.Repeat("a", pluginsdk.MaxNetFetchSetCookieBytes+1)
		exactMaxVal := "max=" + strings.Repeat("b", pluginsdk.MaxNetFetchSetCookieBytes-len("max="))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// 先塞入空值与超长值，再塞入超过上限的合法 Cookie
			w.Header().Add("Set-Cookie", "   ")
			w.Header().Add("Set-Cookie", oversizedVal)
			w.Header().Add("Set-Cookie", exactMaxVal)
			for i := 1; i <= pluginsdk.MaxNetFetchSetCookies+10; i++ {
				w.Header().Add("Set-Cookie", fmt.Sprintf("k%d=v%d; Path=/", i, i))
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer srv.Close()

		adapter := &pluginNetFetchAdapter{allowPrivateForTest: true}
		resp, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
			Method:                 http.MethodGet,
			URL:                    srv.URL + "/many-cookies",
			IncludeResponseCookies: true,
		})
		if err != nil {
			t.Fatalf("NetFetch many-cookies failed: %v", err)
		}
		if len(resp.SetCookies) != pluginsdk.MaxNetFetchSetCookies {
			t.Fatalf("len(resp.SetCookies) = %d, want cap %d", len(resp.SetCookies), pluginsdk.MaxNetFetchSetCookies)
		}
		if resp.SetCookies[0] != exactMaxVal {
			t.Fatalf("expected exact 4 KiB cookie preserved at index 0, got len=%d", len(resp.SetCookies[0]))
		}
		if resp.SetCookies[1] != "k1=v1; Path=/" {
			t.Fatalf("expected k1 at index 1, got %q", resp.SetCookies[1])
		}
		for _, sc := range resp.SetCookies {
			if len(sc) > pluginsdk.MaxNetFetchSetCookieBytes {
				t.Fatalf("cookie exceeded %d bytes: len=%d", pluginsdk.MaxNetFetchSetCookieBytes, len(sc))
			}
		}
	})

	t.Run("opt_in_drops_control_chars_from_raw_upstream_set_cookie", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tcp failed: %v", err)
		}
		defer ln.Close()

		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			// HTAB (0x09) 可穿过 Go net/http 响应头解析器，验证业务层控制字符护栏仍能将其剔除。
			rawResp := "HTTP/1.1 200 OK\r\n" +
				"Set-Cookie: bad=val\ttab; Path=/\r\n" +
				"Set-Cookie: good=ok_val; Path=/\r\n" +
				"Content-Length: 2\r\n" +
				"Connection: close\r\n\r\n" +
				"ok"
			_, _ = conn.Write([]byte(rawResp))
		}()

		adapter := &pluginNetFetchAdapter{allowPrivateForTest: true}
		resp, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
			Method:                 http.MethodGet,
			URL:                    "http://" + ln.Addr().String() + "/ctrl-cookie",
			IncludeResponseCookies: true,
		})
		if err != nil {
			t.Fatalf("NetFetch ctrl-cookie failed: %v", err)
		}
		want := []string{"good=ok_val; Path=/"}
		if !slices.Equal(resp.SetCookies, want) {
			t.Fatalf("resp.SetCookies = %#v, want %#v", resp.SetCookies, want)
		}
	})
}

func TestIssue614_NetFetchNoRedirectLocation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/r301-abs":
			w.Header().Set("Location", "https://example.com/api/v2/checkin?lang=zh")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/r302-rel":
			w.Header().Set("Location", "  /login?next=%2Faccount  ")
			w.Header().Add("Set-Cookie", "sid=from302; Expires=Wed, 21 Oct 2026 07:28:00 GMT; Path=/")
			w.WriteHeader(http.StatusFound)
		case "/r307-userinfo":
			w.Header().Set("Location", "https://alice:super-secret@example.com:8443/private?email=user@example.com#done")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/r308-proto-rel-userinfo":
			w.Header().Set("Location", "//bob:pw@example.com/redirected")
			w.WriteHeader(http.StatusPermanentRedirect)
		case "/r302-bad-scheme":
			w.Header().Set("Location", "javascript:alert(1)")
			w.WriteHeader(http.StatusFound)
		case "/r302-too-long":
			w.Header().Set("Location", "https://example.com/"+strings.Repeat("x", pluginsdk.MaxNetFetchLocationBytes))
			w.WriteHeader(http.StatusFound)
		case "/r302-to-target":
			w.Header().Set("Location", "/target-with-location")
			w.WriteHeader(http.StatusFound)
		case "/target-with-location":
			w.Header().Set("Location", "https://example.com/should-not-expose-on-200")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("final-200"))
		case "/status-201":
			w.Header().Set("Location", "https://example.com/created/1")
			w.WriteHeader(http.StatusCreated)
		case "/status-403":
			w.Header().Set("Location", "https://example.com/login")
			w.WriteHeader(http.StatusForbidden)
		case "/status-500":
			w.Header().Set("Location", "https://example.com/error")
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := &pluginNetFetchAdapter{allowPrivateForTest: true}
	ctx := context.Background()

	t.Run("no_redirect_3xx_returns_sanitized_location_only_in_dedicated_field", func(t *testing.T) {
		cases := []struct {
			name         string
			path         string
			includeCook  bool
			wantStatus   int
			wantLocation string
			wantCookies  []string
		}{
			{
				name:         "301_absolute_url",
				path:         "/r301-abs",
				wantStatus:   http.StatusMovedPermanently,
				wantLocation: "https://example.com/api/v2/checkin?lang=zh",
			},
			{
				name:         "302_relative_path_trimmed_with_opt_in_cookie",
				path:         "/r302-rel",
				includeCook:  true,
				wantStatus:   http.StatusFound,
				wantLocation: "/login?next=%2Faccount",
				wantCookies:  []string{"sid=from302; Expires=Wed, 21 Oct 2026 07:28:00 GMT; Path=/"},
			},
			{
				name:         "307_strips_userinfo_and_preserves_port_query_fragment",
				path:         "/r307-userinfo",
				wantStatus:   http.StatusTemporaryRedirect,
				wantLocation: "https://example.com:8443/private?email=user@example.com#done",
			},
			{
				name:         "308_protocol_relative_strips_userinfo",
				path:         "/r308-proto-rel-userinfo",
				wantStatus:   http.StatusPermanentRedirect,
				wantLocation: "//example.com/redirected",
			},
			{
				name:         "302_disallowed_scheme_dropped",
				path:         "/r302-bad-scheme",
				wantStatus:   http.StatusFound,
				wantLocation: "",
			},
			{
				name:         "302_oversized_location_dropped",
				path:         "/r302-too-long",
				wantStatus:   http.StatusFound,
				wantLocation: "",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
					Method:                 http.MethodGet,
					URL:                    srv.URL + tc.path,
					FollowRedirects:        boolPtrAPI(false),
					IncludeResponseCookies: tc.includeCook,
				})
				if err != nil {
					t.Fatalf("NetFetch failed: %v", err)
				}
				if resp.StatusCode != tc.wantStatus {
					t.Fatalf("StatusCode = %d, want %d", resp.StatusCode, tc.wantStatus)
				}
				if resp.Location != tc.wantLocation {
					t.Fatalf("Location = %q, want %q", resp.Location, tc.wantLocation)
				}
				if strings.Contains(resp.Location, "super-secret") || strings.Contains(resp.Location, "alice:") || strings.Contains(resp.Location, "bob:") {
					t.Fatalf("userinfo leaked in Location: %q", resp.Location)
				}
				if _, exists := resp.Headers["Location"]; exists {
					t.Fatalf("Location must never be added to Headers map: %+v", resp.Headers)
				}
				if _, exists := resp.Headers["Set-Cookie"]; exists {
					t.Fatalf("Set-Cookie must never be added to Headers map: %+v", resp.Headers)
				}
				if !slices.Equal(resp.SetCookies, tc.wantCookies) {
					t.Fatalf("SetCookies = %#v, want %#v", resp.SetCookies, tc.wantCookies)
				}
			})
		}
	})

	t.Run("follow_redirects_default_or_true_never_returns_location", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			follow *bool
		}{
			{name: "nil_default", follow: nil},
			{name: "explicit_true", follow: boolPtrAPI(true)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
					Method:          http.MethodGet,
					URL:             srv.URL + "/r302-to-target",
					FollowRedirects: tc.follow,
				})
				if err != nil {
					t.Fatalf("NetFetch failed: %v", err)
				}
				if resp.StatusCode != http.StatusOK || resp.Body != "final-200" {
					t.Fatalf("expected followed 200 response, got %+v", resp)
				}
				if resp.Location != "" {
					t.Fatalf("followed request must never return Location, got %q", resp.Location)
				}
			})
		}
	})

	t.Run("non_3xx_never_returns_location_even_when_follow_redirects_false", func(t *testing.T) {
		for _, tc := range []struct {
			path       string
			wantStatus int
		}{
			{path: "/target-with-location", wantStatus: http.StatusOK},
			{path: "/status-201", wantStatus: http.StatusCreated},
			{path: "/status-403", wantStatus: http.StatusForbidden},
			{path: "/status-500", wantStatus: http.StatusInternalServerError},
		} {
			resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
				Method:          http.MethodGet,
				URL:             srv.URL + tc.path,
				FollowRedirects: boolPtrAPI(false),
			})
			if err != nil {
				t.Fatalf("NetFetch %s failed: %v", tc.path, err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("path %s status = %d, want %d", tc.path, resp.StatusCode, tc.wantStatus)
			}
			if resp.Location != "" {
				t.Fatalf("non-3xx path %s (status=%d) must not return Location, got %q", tc.path, resp.StatusCode, resp.Location)
			}
		}
	})

	t.Run("raw_upstream_location_with_control_chars_rejected", func(t *testing.T) {
		// 1) 300 Multiple Choices 不走 net/http 重定向 URL 预解析，直接命中宿主业务层 SanitizeNetFetchLocation 清洗器
		ln300, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tcp failed: %v", err)
		}
		defer ln300.Close()

		go func() {
			conn, err := ln300.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			rawResp := "HTTP/1.1 300 Multiple Choices\r\n" +
				"location: https://example.com/bad\tpath\r\n" +
				"Content-Length: 0\r\n" +
				"Connection: close\r\n\r\n"
			_, _ = conn.Write([]byte(rawResp))
		}()

		resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method:          http.MethodGet,
			URL:             "http://" + ln300.Addr().String() + "/bad-loc-300",
			FollowRedirects: boolPtrAPI(false),
		})
		if err != nil {
			t.Fatalf("NetFetch bad-loc-300 failed: %v", err)
		}
		if resp.StatusCode != http.StatusMultipleChoices {
			t.Fatalf("StatusCode = %d, want 300", resp.StatusCode)
		}
		if resp.Location != "" {
			t.Fatalf("Location with HTAB control char must be rejected, got %q", resp.Location)
		}

		// 2) 302 Found 带控制字符 Location 在传输层即 fail-closed 拦截，绝不泄露非法 Location
		ln302, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tcp failed: %v", err)
		}
		defer ln302.Close()

		go func() {
			conn, err := ln302.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			rawResp := "HTTP/1.1 302 Found\r\n" +
				"location: https://example.com/bad\tpath\r\n" +
				"Content-Length: 0\r\n" +
				"Connection: close\r\n\r\n"
			_, _ = conn.Write([]byte(rawResp))
		}()

		resp302, err302 := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method:          http.MethodGet,
			URL:             "http://" + ln302.Addr().String() + "/bad-loc-302",
			FollowRedirects: boolPtrAPI(false),
		})
		if err302 == nil && resp302 != nil && resp302.Location != "" {
			t.Fatalf("302 Location with control char must never be returned, got %q", resp302.Location)
		}
	})
}
