package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type mockSiteFetchProvider struct {
	sites    []pluginsdk.SiteSummary
	profiles map[int64]*SiteFetchProfile
}

func (m *mockSiteFetchProvider) ListSites(_ context.Context) ([]pluginsdk.SiteSummary, error) {
	return m.sites, nil
}

func (m *mockSiteFetchProvider) GetSiteFetchProfile(_ context.Context, siteID int64) (*SiteFetchProfile, error) {
	if p, ok := m.profiles[siteID]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, nil
}

func startTestBridge(t *testing.T, granted []string, provider *mockSiteFetchProvider) (*pluginsdk.HostClient, func()) {
	t.Helper()
	tmpDir := t.TempDir()
	token := "test-scoped-token"

	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{
		Sites: provider,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  pluginsdk.CurrentAPIVersion,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "AutoSignInTest",
			Name:        "AutoSignInTest",
			Version:     "1.0.0",
			Binary:      "autosignin-test",
			Permissions: granted,
		},
		grants: &PluginGrantRecord{
			PluginID: "AutoSignInTest",
			Version:  "1.0.0",
			Granted:  granted,
		},
	}
	mgr.mu.Lock()
	mgr.plugins["AutoSignInTest"] = mp
	mgr.tokenIndex[token] = mp
	mgr.mu.Unlock()

	cleanup := func() {
		_ = mgr.Shutdown(context.Background())
	}
	return pluginsdk.NewHostClient(mgr.hostSocketPath, token), cleanup
}

func TestSiteFetch_PermissionDenied403(t *testing.T) {
	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {ID: 1, Name: "PTTest", Domain: "pt.example.test", URL: "https://pt.example.test", Enabled: true},
		},
	}
	// 仅授予 site:read，未授予 site:fetch
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteRead}, provider)
	defer cleanup()

	_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		URL:    "/attendance.php",
	})
	if !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("未授权 site:fetch 应返回 ErrForbidden (403)，实际: %v", err)
	}
}

func TestSiteFetch_CookieUAInject_And_HeaderSanitize(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	var gotCookie, gotUA, gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		gotUA = r.Header.Get("User-Agent")
		gotCustom = r.Header.Get("X-Custom-Header")

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Add("Set-Cookie", "secret_session=abc123; HttpOnly")
		w.Header().Add("Set-Cookie2", "legacy_cookie=xyz")
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("签到成功"))
	}))
	defer srv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {
				ID:      1,
				Name:    "ExamplePT",
				Domain:  "pt.example.test",
				URL:     srv.URL,
				Cookie:  "uid=1001; pass=host-secret-cookie",
				UA:      "HostInjectedUA/2.0",
				Enabled: true,
			},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	resp, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		URL:    "/attendance.php",
		Headers: map[string]string{
			"Cookie":          "spoofed=evil",
			"User-Agent":      "SpoofedUA/1.0",
			"Host":            "evil.example.test",
			"X-Custom-Header": "allowed-value",
		},
	})
	if err != nil {
		t.Fatalf("SiteFetch failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK || resp.Body != "签到成功" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if gotCookie != "uid=1001; pass=host-secret-cookie" {
		t.Fatalf("宿主 Cookie 注入或防覆盖失败，got=%q", gotCookie)
	}
	if gotUA != "HostInjectedUA/2.0" {
		t.Fatalf("宿主 UA 注入或防覆盖失败，got=%q", gotUA)
	}
	if gotCustom != "allowed-value" {
		t.Fatalf("自定义非敏感头未透传，got=%q", gotCustom)
	}
	for k := range resp.Headers {
		kl := strings.ToLower(k)
		if kl == "set-cookie" || kl == "set-cookie2" {
			t.Fatalf("响应头未剥离敏感字段 %q", k)
		}
	}
	if resp.Headers["ETag"] != `"v1"` {
		t.Fatalf("预期保留非敏感响应头 ETag，实际 %+v", resp.Headers)
	}
}

func TestSiteFetch_DefaultURL_RelativePath_And_POST(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"method": r.Method,
			"path":   r.URL.RequestURI(),
			"body":   string(body),
		})
	}))
	defer srv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			2: {ID: 2, Name: "PostPT", Domain: "pt.example.test", URL: srv.URL + "/index.php", Enabled: true},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	// 1. 空 URL 默认站点主地址
	r1, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 2})
	if err != nil {
		t.Fatalf("空 URL 默认站点主地址失败: %v", err)
	}
	if !strings.Contains(r1.Body, `"/index.php"`) || !strings.Contains(r1.Body, `"GET"`) {
		t.Fatalf("默认主地址解析异常: %s", r1.Body)
	}

	// 2. 相对路径 + POST
	r2, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 2,
		Method: http.MethodPost,
		URL:    "/api/checkin?source=plugin",
		Body:   "action=sign",
	})
	if err != nil {
		t.Fatalf("POST 相对路径请求失败: %v", err)
	}
	if !strings.Contains(r2.Body, `"POST"`) || !strings.Contains(r2.Body, `"/api/checkin?source=plugin"`) || !strings.Contains(r2.Body, `"action=sign"`) {
		t.Fatalf("POST 请求结果异常: %s", r2.Body)
	}
}

func TestSiteFetch_CrossDomainBlocked(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {ID: 1, Name: "SiteA", Domain: "site-a.example.test", URL: "https://site-a.example.test", Enabled: true},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	blockedTargets := []string{
		"https://site-b.example.test/steal",
		"//evil.example.com/steal",
		"http://site-a.example.test/downgrade",
		"https://site-a.example.test:8443/port-mismatch",
		"ftp://site-a.example.test/file",
		"https://user:pass@site-a.example.test/",
	}
	for _, target := range blockedTargets {
		_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
			SiteID: 1,
			URL:    target,
		})
		if !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("跨域名或非法协议 %q 应返回 403 ErrForbidden，实际: %v", target, err)
		}
	}
}

func TestSiteFetch_CrossSiteRedirectBlocked_NoCookieLeak(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	var evilHit atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHit.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	var siteSrv *httptest.Server
	siteSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross-redirect":
			http.Redirect(w, r, evilSrv.URL+"/collect", http.StatusFound)
		case "/same-redirect":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			_, _ = w.Write([]byte("cookie=" + r.Header.Get("Cookie")))
		}
	}))
	defer siteSrv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {
				ID:      1,
				Name:    "SiteA",
				Domain:  "pt.example.test",
				URL:     siteSrv.URL,
				Cookie:  "secret=do-not-leak",
				Enabled: true,
			},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	// 1. 跨站重定向必须被拦截，且 evilSrv 收到 0 次请求
	_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		URL:    "/cross-redirect",
	})
	if !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("跨站重定向应被 403 拦截，实际: %v", err)
	}
	if evilHit.Load() != 0 {
		t.Fatalf("跨站重定向目标不应收到任何请求，实际收到 %d 次", evilHit.Load())
	}

	// 2. 同域重定向应正常跟随且保持 Cookie
	resp, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		URL:    "/same-redirect",
	})
	if err != nil {
		t.Fatalf("同域重定向应成功: %v", err)
	}
	if resp.Body != "cookie=secret=do-not-leak" {
		t.Fatalf("同域重定向后 Cookie 未保持: %q", resp.Body)
	}
}

func TestSiteFetch_SSRFBlocked_And_SiteNotFound(t *testing.T) {
	// 确保 SSRF 护栏默认开启
	if siteFetchAllowLoopbackForTest {
		t.Fatalf("siteFetchAllowLoopbackForTest 必须默认为 false")
	}

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			10: {ID: 10, Name: "Localhost", Domain: "localhost", URL: "http://localhost:8080", Enabled: true},
			11: {ID: 11, Name: "Loopback", Domain: "127.0.0.1", URL: "http://127.0.0.1:8080", Enabled: true},
			12: {ID: 12, Name: "IMDS", Domain: "169.254.169.254", URL: "http://169.254.169.254/latest/meta-data/", Enabled: true},
			13: {ID: 13, Name: "Private", Domain: "10.0.0.1", URL: "http://10.0.0.1/admin", Enabled: true},
			14: {ID: 14, Name: "IPv6Loopback", Domain: "::1", URL: "http://[::1]/", Enabled: true},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	for _, id := range []int64{10, 11, 12, 13, 14} {
		_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: id})
		if !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("SSRF 目标 site_id=%d 应返回 403 ErrForbidden，实际: %v", id, err)
		}
	}

	// 站点不存在
	_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 9999})
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("站点不存在应返回 404 错误，实际: %v", err)
	}
}
