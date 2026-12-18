package chain

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

func TestFetchRSSFeeds_Issue95_URLQueryCat401TimeoutAndEOFNotAuthFailed(t *testing.T) {
	ctx := context.Background()

	timeoutSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(180 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer timeoutSrv.Close()

	eofSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer eofSrv.Close()

	repo := &memCCSiteRepo{
		sites: []indexer.RuntimeSiteConfig{
			{
				ID:       1,
				Name:     "TestSiteTimeout",
				Domain:   "site-a.example.com",
				URL:      timeoutSrv.URL,
				RSS:      timeoutSrv.URL + "/torrentrss.php?rows=50&cat401=1&cat402=1&passkey=secret_placeholder",
				Cookie:   "uid=test_cookie_placeholder",
				IsActive: true,
			},
			{
				ID:       2,
				Name:     "TestSiteEOF",
				Domain:   "site-b.example.com",
				URL:      eofSrv.URL,
				RSS:      eofSrv.URL + "/torrentrss.php?rows=50&cat401=1&cat403=1&passkey=secret_placeholder",
				Cookie:   "uid=test_cookie_placeholder",
				IsActive: true,
			},
		},
	}

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("加载站点 registry 失败: %v", err)
	}
	authMgr := newAuthenticatedTestSiteAuth(t, reg)
	sentinel := indexer.NewSiteHealthSentinel(nil)
	sc := NewSiteChain(reg, authMgr, sentinel, nil, repo)
	sc.SetHTTPClient(&http.Client{Timeout: 40 * time.Millisecond})

	if _, err := sc.FetchRSSFeeds(ctx, nil, 2); err != nil {
		t.Fatalf("FetchRSSFeeds 不应返回致命 error: %v", err)
	}

	for _, dom := range []string{"site-a.example.com", "site-b.example.com"} {
		st := sentinel.GetStatus(dom)
		if st.AuthFailed {
			t.Fatalf("站点 %s 超时/EOF 不应误判 AuthFailed=true（URL 含 cat401/cat403）: %+v", dom, st)
		}
		if st.ConsecutiveFails != 1 {
			t.Fatalf("站点 %s 期望 fails=1，实际 %d", dom, st.ConsecutiveFails)
		}
		if st.CircuitOpen {
			t.Fatalf("站点 %s 单次超时/EOF 不应立即触发 30 分钟熔断: %+v", dom, st)
		}
		if strings.Contains(st.LastError, "secret_placeholder") {
			t.Fatalf("站点 %s 健康哨兵 LastError 不应泄露敏感 passkey: %q", dom, st.LastError)
		}
	}
}

func TestFetchRSSFeeds_Issue95_TrueAuthFailureTripsImmediately(t *testing.T) {
	ctx := context.Background()

	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))

		repo := &memCCSiteRepo{
			sites: []indexer.RuntimeSiteConfig{
				{
					ID:       1,
					Name:     "TestSiteAuthFail",
					Domain:   "tracker.example.com",
					URL:      srv.URL,
					RSS:      srv.URL + "/torrentrss.php?passkey=test_passkey_placeholder",
					Cookie:   "uid=expired_cookie_placeholder",
					IsActive: true,
				},
			},
		}

		reg, err := indexer.NewBundleRegistry("")
		if err != nil {
			srv.Close()
			t.Fatalf("加载站点 registry 失败: %v", err)
		}
		authMgr := newAuthenticatedTestSiteAuth(t, reg)
		sentinel := indexer.NewSiteHealthSentinel(nil)
		sc := NewSiteChain(reg, authMgr, sentinel, nil, repo)
		sc.SetHTTPClient(srv.Client())

		_, err = sc.FetchRSSFeeds(ctx, nil, 1)
		srv.Close()
		if err != nil {
			t.Fatalf("FetchRSSFeeds(HTTP %d) 返回异常 err: %v", code, err)
		}

		st := sentinel.GetStatus("tracker.example.com")
		if !st.AuthFailed {
			t.Fatalf("RSS 返回 HTTP %d 应标记 AuthFailed=true: %+v", code, st)
		}
		if !st.CircuitOpen {
			t.Fatalf("RSS 返回 HTTP %d 应立即触发健康熔断: %+v", code, st)
		}
	}
}

func TestRefreshAllUserData_Issue95_5xxAndTimeoutDoNotTripAsAuthFailed(t *testing.T) {
	ctx := context.Background()

	for _, code := range []int{
		http.StatusBadGateway,
		http.StatusInternalServerError,
		http.StatusServiceUnavailable,
		http.StatusNotFound,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte("upstream unavailable"))
		}))

		repo := &memCCSiteRepo{
			sites: []indexer.RuntimeSiteConfig{
				{
					ID:       1,
					Name:     "TestSite",
					Domain:   "site-a.example.com",
					URL:      srv.URL,
					Cookie:   "uid=test_cookie_placeholder",
					IsActive: true,
				},
			},
		}

		reg, err := indexer.NewBundleRegistry("")
		if err != nil {
			t.Fatalf("加载站点 registry 失败: %v", err)
		}
		authMgr := newAuthenticatedTestSiteAuth(t, reg)
		sentinel := indexer.NewSiteHealthSentinel(nil)
		udEng := indexer.NewUserDataEngine(srv.Client())
		sc := NewSiteChain(reg, authMgr, sentinel, udEng, repo)
		sc.SetHTTPClient(srv.Client())

		if _, err := sc.RefreshAllUserData(ctx, 1); err != nil {
			srv.Close()
			t.Fatalf("RefreshAllUserData(HTTP %d) 失败: %v", code, err)
		}

		st := sentinel.GetStatus("site-a.example.com")
		if st.AuthFailed {
			srv.Close()
			t.Fatalf("UserData HTTP %d 不应标记 AuthFailed=true: %+v", code, st)
		}
		if st.ConsecutiveFails != 1 {
			srv.Close()
			t.Fatalf("UserData HTTP %d 单次失败期望 fails=1，实际 %d", code, st.ConsecutiveFails)
		}
		if st.CircuitOpen {
			srv.Close()
			t.Fatalf("UserData HTTP %d 单次失败不应立即触发 30 分钟熔断: %+v", code, st)
		}

		// 连续失败达到阈值（默认 3 次）后应按常规连续失败熔断，但仍不标记 AuthFailed
		_, _ = sc.RefreshAllUserData(ctx, 1)
		_, _ = sc.RefreshAllUserData(ctx, 1)
		srv.Close()

		st = sentinel.GetStatus("site-a.example.com")
		if st.AuthFailed {
			t.Fatalf("UserData HTTP %d 连续失败熔断也不应标记 AuthFailed=true: %+v", code, st)
		}
		if !st.CircuitOpen || st.ConsecutiveFails != indexer.DefaultCircuitThreshold {
			t.Fatalf("UserData HTTP %d 连续 %d 次失败后应触发常规熔断: %+v", code, indexer.DefaultCircuitThreshold, st)
		}
	}
}

func TestRefreshAllUserData_Issue95_TrueAuthFailureTripsImmediately(t *testing.T) {
	ctx := context.Background()

	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			w.WriteHeader(http.StatusUnauthorized)
		case 1:
			w.WriteHeader(http.StatusForbidden)
		case 2:
			if r.URL.Path == "/login.php" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(`<html><body><form action="takelogin.php"><input name="username"/><input type="password"/></form></body></html>`))
				return
			}
			http.Redirect(w, r, "/login.php", http.StatusFound)
		}
	}))
	defer srv.Close()

	for m := int32(0); m <= 2; m++ {
		mode.Store(m)
		repo := &memCCSiteRepo{
			sites: []indexer.RuntimeSiteConfig{
				{
					ID:       1,
					Name:     "TestAuthSite",
					Domain:   "tracker.example.com",
					URL:      srv.URL,
					Cookie:   "uid=expired_cookie_placeholder",
					IsActive: true,
				},
			},
		}
		reg, err := indexer.NewBundleRegistry("")
		if err != nil {
			t.Fatalf("加载站点 registry 失败: %v", err)
		}
		authMgr := newAuthenticatedTestSiteAuth(t, reg)
		sentinel := indexer.NewSiteHealthSentinel(nil)
		udEng := indexer.NewUserDataEngine(srv.Client())
		sc := NewSiteChain(reg, authMgr, sentinel, udEng, repo)
		sc.SetHTTPClient(srv.Client())

		if _, err := sc.RefreshAllUserData(ctx, 1); err != nil {
			t.Fatalf("mode=%d RefreshAllUserData 失败: %v", m, err)
		}
		st := sentinel.GetStatus("tracker.example.com")
		if !st.AuthFailed || !st.CircuitOpen {
			t.Fatalf("mode=%d UserData 真实鉴权失效必须标记 AuthFailed=true 并立即熔断，实际 %+v", m, st)
		}
	}
}
