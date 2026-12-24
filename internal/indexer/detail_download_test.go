package indexer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestFetchDetailDownloadURL_ExtractAndSecurityGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("ExtractsRelativeDownloadPHPWithPasskeyAndUnescapesAmp", func(t *testing.T) {
		var gotCookie string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotCookie = r.Header.Get("Cookie")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body>
				<a href="download.php?id=555">普通链接</a>
				<a href="download.php?id=555&amp;passkey=FAKE_KEY_999">带鉴权链接</a>
			</body></html>`))
		}))
		defer srv.Close()

		got, err := FetchDetailDownloadURL(ctx, srv.Client(), DetailDownloadFetchOptions{
			PageURL:           srv.URL + "/details.php?id=555",
			Cookie:            "uid=1; pass=FAKE_COOKIE",
			SiteName:          "DemoSite",
			AllowedSiteDomain: "demo.example.invalid",
			AllowedSiteURL:    srv.URL,
		})
		if err != nil {
			t.Fatalf("FetchDetailDownloadURL 失败: %v", err)
		}
		if gotCookie != "uid=1; pass=FAKE_COOKIE" {
			t.Fatalf("未附带站点 Cookie: %q", gotCookie)
		}
		if got != srv.URL+"/download.php?id=555&passkey=FAKE_KEY_999" {
			t.Fatalf("应优先提取带 passkey 的完整下载链接，实际=%q", got)
		}
	})

	t.Run("RejectsMismatchedSiteDomainBeforeSendingCookie", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = w.Write([]byte(`<a href="download.php?id=1&passkey=FAKE">dl</a>`))
		}))
		defer srv.Close()

		_, err := FetchDetailDownloadURL(ctx, srv.Client(), DetailDownloadFetchOptions{
			PageURL:           srv.URL + "/details.php?id=1",
			Cookie:            "uid=1; pass=FAKE_SECRET_COOKIE",
			SiteName:          "DemoSite",
			AllowedSiteDomain: "other-site.example.invalid",
			AllowedSiteURL:    "https://other-site.example.invalid",
		})
		if err == nil || !strings.Contains(err.Error(), "不匹配") {
			t.Fatalf("域名不匹配时应被安全拦截，实际 err=%v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("域名不匹配时绝不可发起实际请求，实际命中=%d", hits.Load())
		}
	})

	t.Run("BlocksSSRFRedirectToLoopback", func(t *testing.T) {
		var secretHits atomic.Int32
		internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			secretHits.Add(1)
			_, _ = w.Write([]byte(`<a href="download.php?id=1&passkey=FAKE">dl</a>`))
		}))
		defer internalSrv.Close()

		outerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, internalSrv.URL+"/secret", http.StatusFound)
		}))
		defer outerSrv.Close()

		_, err := FetchDetailDownloadURL(ctx, outerSrv.Client(), DetailDownloadFetchOptions{
			PageURL:        outerSrv.URL + "/details.php?id=1",
			Cookie:         "uid=1; pass=FAKE_SECRET_COOKIE",
			SiteName:       "DemoSite",
			AllowedSiteURL: outerSrv.URL,
		})
		if err == nil {
			t.Fatalf("302 重定向到回环地址必须被 SSRF 拦截")
		}
		if secretHits.Load() != 0 {
			t.Fatalf("回环内网目标被命中 %d 次", secretHits.Load())
		}
	})

	t.Run("RejectsLoginPage", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`<html><body><form action="takelogin.php"><input name="username"/><input type="password" name="password"/></form></body></html>`))
		}))
		defer srv.Close()

		_, err := FetchDetailDownloadURL(ctx, srv.Client(), DetailDownloadFetchOptions{
			PageURL:        srv.URL + "/details.php?id=1",
			SiteName:       "DemoSite",
			AllowedSiteURL: srv.URL,
		})
		if err == nil || !strings.Contains(err.Error(), "登录") {
			t.Fatalf("登录拦截页必须返回明确错误，实际 err=%v", err)
		}
	})
}
