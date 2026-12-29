package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func boolPtrAPI(v bool) *bool { return &v }

func TestIssue539_NetFetchPutMethodAndGuards(t *testing.T) {
	t.Run("put_with_json_and_text_body_and_headers", func(t *testing.T) {
		var gotMethod, gotBody, gotCT, gotCustom, gotHost string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotCT = r.Header.Get("Content-Type")
			gotCustom = r.Header.Get("X-Idempotency-Key")
			gotHost = r.Host
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Request-Id", "req-put-1")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"saved":true}`))
		}))
		defer srv.Close()

		adapter := &pluginNetFetchAdapter{allowPrivateForTest: true}
		ctx := context.Background()

		// 1) 标准 PUT + JSON 请求体 + 忽略伪造 Host / Content-Length
		resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodPut,
			URL:    srv.URL + "/v1/snapshot",
			Headers: map[string]string{
				"Content-Type":      "application/json",
				"X-Idempotency-Key": "idem-001",
				"Host":              "spoofed.invalid",
				"Content-Length":    "99999",
			},
			Body: `{"items":[1,2,3]}`,
		})
		if err != nil {
			t.Fatalf("PUT NetFetch failed: %v", err)
		}
		if gotMethod != http.MethodPut {
			t.Fatalf("upstream method = %q, want PUT", gotMethod)
		}
		if gotBody != `{"items":[1,2,3]}` {
			t.Fatalf("upstream body = %q, want JSON body", gotBody)
		}
		if gotCT != "application/json" || gotCustom != "idem-001" {
			t.Fatalf("unexpected upstream headers: ct=%q custom=%q", gotCT, gotCustom)
		}
		if gotHost == "spoofed.invalid" {
			t.Fatalf("Host header must be stripped, got %q", gotHost)
		}
		if resp.StatusCode != http.StatusOK || resp.Body != `{"saved":true}` || resp.Headers["X-Request-Id"] != "req-put-1" {
			t.Fatalf("unexpected response: %+v", resp)
		}

		// 2) 小写 "put" + 纯文本请求体
		resp, err = adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method:  "  put ",
			URL:     srv.URL + "/v1/text",
			Headers: map[string]string{"Content-Type": "text/plain"},
			Body:    "plain-payload",
		})
		if err != nil {
			t.Fatalf("lowercase put NetFetch failed: %v", err)
		}
		if gotMethod != http.MethodPut || gotBody != "plain-payload" || gotCT != "text/plain" {
			t.Fatalf("unexpected lowercase put delivery: method=%q body=%q ct=%q", gotMethod, gotBody, gotCT)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
	})

	t.Run("disallowed_methods_rejected", func(t *testing.T) {
		adapter := &pluginNetFetchAdapter{allowPrivateForTest: true}
		for _, method := range []string{http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions} {
			resp, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
				Method: method,
				URL:    "https://example.invalid/api",
			})
			if err == nil || resp != nil {
				t.Fatalf("method %s must be rejected, got resp=%+v err=%v", method, resp, err)
			}
			if !strings.Contains(err.Error(), "仅支持 GET/POST/PUT 方法") {
				t.Fatalf("unexpected rejection error for %s: %v", method, err)
			}
		}
	})

	t.Run("put_reuses_ssrf_guard", func(t *testing.T) {
		domain.SetAllowedPrivateRangesResolver(nil)
		t.Cleanup(func() { domain.SetAllowedPrivateRangesResolver(nil) })
		t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")

		adapter := &pluginNetFetchAdapter{}
		for _, badURL := range []string{
			"http://127.0.0.1/admin",
			"http://10.0.0.1/internal",
			"http://169.254.169.254/latest/meta-data/",
		} {
			_, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
				Method: http.MethodPut,
				URL:    badURL,
				Body:   `{"k":"v"}`,
			})
			if !errors.Is(err, notify.ErrSSRFBlocked) {
				t.Fatalf("PUT %q expected ErrSSRFBlocked, got %v", badURL, err)
			}
		}
	})

	t.Run("put_reuses_response_body_8MiB_limit", func(t *testing.T) {
		oversized := bytes.Repeat([]byte("p"), int(maxNetFetchResponseBytes)+1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(oversized)
		}))
		defer srv.Close()

		adapter := &pluginNetFetchAdapter{allowPrivateForTest: true}
		resp, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
			Method: http.MethodPut,
			URL:    srv.URL + "/large-put",
			Body:   `{"probe":true}`,
		})
		if !errors.Is(err, pluginsdk.ErrResponseTooLarge) || resp != nil {
			t.Fatalf("PUT oversized response expected ErrResponseTooLarge, got resp=%+v err=%v", resp, err)
		}
	})

	t.Run("put_reuses_host_proxy_and_fail_closed_on_invalid_proxy", func(t *testing.T) {
		var proxyHits atomic.Int32
		var gotProxyMethod, gotProxyBody string
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxyHits.Add(1)
			gotProxyMethod = r.Method
			b, _ := io.ReadAll(r.Body)
			gotProxyBody = string(b)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("CF-Ray", "proxy-ray-01")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"via":"proxy"}`))
		}))
		defer proxySrv.Close()

		adapter := &pluginNetFetchAdapter{
			allowPrivateForTest: true,
			proxyURLProvider:    func(context.Context) string { return proxySrv.URL },
		}
		resp, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
			Method:   http.MethodPut,
			URL:      "http://1.1.1.1/api/webhook",
			Body:     `{"enabled":false}`,
			UseProxy: true,
		})
		if err != nil {
			t.Fatalf("PUT via proxy failed: %v", err)
		}
		if proxyHits.Load() != 1 || gotProxyMethod != http.MethodPut || gotProxyBody != `{"enabled":false}` {
			t.Fatalf("proxy did not receive expected PUT request: hits=%d method=%q body=%q", proxyHits.Load(), gotProxyMethod, gotProxyBody)
		}
		if resp.StatusCode != http.StatusOK || resp.Headers["CF-Ray"] != "proxy-ray-01" {
			t.Fatalf("unexpected proxied response: %+v", resp)
		}

		badProxyAdapter := &pluginNetFetchAdapter{
			allowPrivateForTest: true,
			proxyURLProvider:    func(context.Context) string { return "ftp://invalid-scheme.example:8080" },
		}
		_, err = badProxyAdapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
			Method:   http.MethodPut,
			URL:      "http://1.1.1.1/api/webhook",
			Body:     `{}`,
			UseProxy: true,
		})
		if !errors.Is(err, domain.ErrInvalidProxyURL) {
			t.Fatalf("expected ErrInvalidProxyURL on invalid proxy, got %v", err)
		}
	})
}

func TestIssue539_NetFetchFollowRedirectsControl(t *testing.T) {
	var targetHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/r301":
			w.Header().Set("Location", "/target")
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("X-Request-Id", "req-301")
			w.Header().Set("X-Trace-Id", "trace-301")
			w.Header().Set("CF-Ray", "ray-301")
			w.Header().Set("Set-Cookie", "sid=secret")
			w.WriteHeader(http.StatusMovedPermanently)
			_, _ = w.Write([]byte("moved-301"))
		case "/r302":
			w.Header().Set("Location", "/target")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Request-Id", "req-302")
			w.WriteHeader(http.StatusFound)
			_, _ = w.Write([]byte(`{"hop":302}`))
		case "/r307":
			w.Header().Set("Location", "/target")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Trace-Id", "trace-307")
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = w.Write([]byte(`{"hop":307}`))
		case "/r308":
			w.Header().Set("Location", "/target")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("CF-Ray", "ray-308")
			w.WriteHeader(http.StatusPermanentRedirect)
			_, _ = w.Write([]byte(`{"hop":308}`))
		case "/loop":
			w.Header().Set("Location", "/loop")
			w.WriteHeader(http.StatusFound)
		case "/target":
			targetHits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("final-target-" + r.Method))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := &pluginNetFetchAdapter{allowPrivateForTest: true}
	ctx := context.Background()

	t.Run("default_nil_and_true_follow_redirects_up_to_5_hops", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			follow *bool
		}{
			{name: "nil_default", follow: nil},
			{name: "explicit_true", follow: boolPtrAPI(true)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				targetHits.Store(0)
				resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
					Method:          http.MethodGet,
					URL:             srv.URL + "/r302",
					FollowRedirects: tc.follow,
				})
				if err != nil {
					t.Fatalf("expected redirect to succeed, got err=%v", err)
				}
				if resp.StatusCode != http.StatusOK || resp.Body != "final-target-GET" {
					t.Fatalf("expected final 200 response, got %+v", resp)
				}
				if targetHits.Load() != 1 {
					t.Fatalf("expected /target hit once, got %d", targetHits.Load())
				}
			})
		}

		// 超过 5 次重定向必须中止并返回明确错误
		_, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method: http.MethodGet,
			URL:    srv.URL + "/loop",
		})
		if err == nil || !strings.Contains(err.Error(), "重定向次数过多") {
			t.Fatalf("expected max redirect error, got %v", err)
		}
	})

	t.Run("follow_redirects_false_returns_3xx_directly_without_following", func(t *testing.T) {
		cases := []struct {
			method     string
			path       string
			wantCode   int
			wantBody   string
			wantHeader string
			wantVal    string
		}{
			{http.MethodGet, "/r301", http.StatusMovedPermanently, "moved-301", "X-Request-Id", "req-301"},
			{http.MethodGet, "/r302", http.StatusFound, `{"hop":302}`, "X-Request-Id", "req-302"},
			{http.MethodPut, "/r307", http.StatusTemporaryRedirect, `{"hop":307}`, "X-Trace-Id", "trace-307"},
			{http.MethodPut, "/r308", http.StatusPermanentRedirect, `{"hop":308}`, "CF-Ray", "ray-308"},
		}
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s_%d", tc.method, tc.wantCode), func(t *testing.T) {
				targetHits.Store(0)
				resp, err := adapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
					Method:          tc.method,
					URL:             srv.URL + tc.path,
					Body:            `{"payload":1}`,
					FollowRedirects: boolPtrAPI(false),
				})
				if err != nil {
					t.Fatalf("FollowRedirects=false must not treat 3xx as error, got %v", err)
				}
				if targetHits.Load() != 0 {
					t.Fatalf("FollowRedirects=false must not follow next hop, targetHits=%d", targetHits.Load())
				}
				if resp.StatusCode != tc.wantCode || resp.Body != tc.wantBody {
					t.Fatalf("unexpected 3xx response: got status=%d body=%q, want status=%d body=%q",
						resp.StatusCode, resp.Body, tc.wantCode, tc.wantBody)
				}
				if resp.Headers[tc.wantHeader] != tc.wantVal {
					t.Fatalf("resp.Headers[%q] = %q, want %q", tc.wantHeader, resp.Headers[tc.wantHeader], tc.wantVal)
				}
				if _, hasLoc := resp.Headers["Location"]; hasLoc {
					t.Fatalf("Location header must remain filtered from whitelist: %+v", resp.Headers)
				}
				if _, hasCookie := resp.Headers["Set-Cookie"]; hasCookie {
					t.Fatalf("Set-Cookie header must remain filtered from whitelist: %+v", resp.Headers)
				}
			})
		}
	})

	t.Run("proxy_path_enforces_per_hop_ssrf_when_following_and_stops_when_disabled", func(t *testing.T) {
		domain.SetAllowedPrivateRangesResolver(nil)
		t.Cleanup(func() { domain.SetAllowedPrivateRangesResolver(nil) })
		t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")

		var hopCount atomic.Int32
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hopCount.Add(1)
			w.Header().Set("Location", "http://127.0.0.1/secret")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Request-Id", "req-proxy-302")
			w.WriteHeader(http.StatusFound)
			_, _ = w.Write([]byte(`{"redirect":"blocked-hop"}`))
		}))
		defer proxySrv.Close()

		// allowPrivateForTest=false，验证生产路径经代理跳转至回环地址时的逐跳 SSRF 校验
		prodAdapter := &pluginNetFetchAdapter{
			allowPrivateForTest: false,
			proxyURLProvider:    func(context.Context) string { return proxySrv.URL },
		}

		// 默认跟随重定向 -> 第二跳指向 127.0.0.1 必须被 SSRF 拦截
		hopCount.Store(0)
		_, err := prodAdapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method:   http.MethodGet,
			URL:      "http://1.1.1.1/start",
			UseProxy: true,
		})
		if !errors.Is(err, notify.ErrSSRFBlocked) {
			t.Fatalf("default redirect to loopback via proxy must hit ErrSSRFBlocked, got %v", err)
		}
		if hopCount.Load() != 1 {
			t.Fatalf("SSRF guard must stop before second hop, hopCount=%d", hopCount.Load())
		}

		// FollowRedirects=false -> 不跟随第二跳，直接返回原始 302 响应与白名单诊断头
		hopCount.Store(0)
		resp, err := prodAdapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			Method:          http.MethodGet,
			URL:             "http://1.1.1.1/start",
			UseProxy:        true,
			FollowRedirects: boolPtrAPI(false),
		})
		if err != nil {
			t.Fatalf("proxy path with FollowRedirects=false failed: %v", err)
		}
		if hopCount.Load() != 1 {
			t.Fatalf("proxy path with FollowRedirects=false must only execute 1 request, got %d", hopCount.Load())
		}
		if resp.StatusCode != http.StatusFound || resp.Headers["X-Request-Id"] != "req-proxy-302" {
			t.Fatalf("unexpected proxy 302 response: %+v", resp)
		}
		if _, hasLoc := resp.Headers["Location"]; hasLoc {
			t.Fatalf("Location header must be filtered: %+v", resp.Headers)
		}
	})
}

func TestIssue539_NetFetchResponseHeaderWhitelist(t *testing.T) {
	// 使用原始 TCP HTTP/1.1 服务端写出非规范大小写的响应头（如 x-request-id、X-TRACE-ID、cf-ray、etag），
	// 验证 NetFetch 大小写不敏感匹配全部 7 个白名单头，并严格过滤所有敏感非白名单头。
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
		body := `{"status":"ok"}`
		rawResp := strings.Join([]string{
			"HTTP/1.1 200 OK",
			"content-type: application/json; charset=utf-8",
			`etag: "abc-123"`,
			"last-modified: Mon, 28 Dec 2026 12:00:00 GMT",
			"retry-after: 42",
			"x-request-id: req-case-insensitive-1",
			"X-TRACE-ID: trace-case-insensitive-2",
			"cf-ray: 8f1234567890abcd-LAX",
			"Set-Cookie: session=top-secret; HttpOnly",
			"Authorization: Bearer sensitive-token",
			"Location: https://example.invalid/next",
			"X-Secret: should-never-leak",
			"Proxy-Authenticate: Basic realm=internal",
			fmt.Sprintf("Content-Length: %d", len(body)),
			"Connection: close",
			"",
			body,
		}, "\r\n")
		_, _ = conn.Write([]byte(rawResp))
	}()

	adapter := &pluginNetFetchAdapter{allowPrivateForTest: true}
	resp, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
		Method: http.MethodGet,
		URL:    "http://" + ln.Addr().String() + "/headers",
	})
	if err != nil {
		t.Fatalf("NetFetch failed: %v", err)
	}

	wantHeaders := map[string]string{
		"Content-Type":  "application/json; charset=utf-8",
		"ETag":          `"abc-123"`,
		"Last-Modified": "Mon, 28 Dec 2026 12:00:00 GMT",
		"Retry-After":   "42",
		"X-Request-Id":  "req-case-insensitive-1",
		"X-Trace-Id":    "trace-case-insensitive-2",
		"CF-Ray":        "8f1234567890abcd-LAX",
	}
	if len(resp.Headers) != len(wantHeaders) {
		t.Fatalf("expected exactly %d whitelisted headers, got %d: %+v", len(wantHeaders), len(resp.Headers), resp.Headers)
	}
	for k, want := range wantHeaders {
		if got := resp.Headers[k]; got != want {
			t.Fatalf("resp.Headers[%q] = %q, want %q (all=%+v)", k, got, want, resp.Headers)
		}
	}
	for _, forbidden := range []string{
		"Set-Cookie", "set-cookie",
		"Authorization", "authorization",
		"Location", "location",
		"X-Secret", "x-secret",
		"Proxy-Authenticate",
	} {
		if _, exists := resp.Headers[forbidden]; exists {
			t.Fatalf("non-whitelisted header %q must be filtered out: %+v", forbidden, resp.Headers)
		}
	}
}
