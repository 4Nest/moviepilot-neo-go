package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestBatch7A_BuildSiteFetchHTTPClientFailClosedOnMalformedProxy(t *testing.T) {
	ctx := context.Background()

	var directHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok-direct"))
	}))
	defer targetSrv.Close()

	// 即便在测试回环放行模式下，非法代理也不得静默降级直连
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	invalidProxies := []string{
		"http://secretuser:p#ssword@127.0.0.1:7890",
		"socks4://127.0.0.1:1080",
		"http://:7890",
		"ftp://127.0.0.1:2121",
	}

	for _, bad := range invalidProxies {
		cli, closeIdle := buildSiteFetchHTTPClient(3*time.Second, &SiteFetchProfile{
			Proxy:    true,
			ProxyURL: bad,
		}, nil)
		if closeIdle != nil {
			defer closeIdle()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetSrv.URL+"/probe", nil)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		resp, err := cli.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		if err == nil || !errors.Is(err, domain.ErrInvalidProxyURL) {
			t.Fatalf("buildSiteFetchHTTPClient(%q) expected ErrInvalidProxyURL, got err=%v", bad, err)
		}
		if strings.Contains(err.Error(), "secretuser") || strings.Contains(err.Error(), "p#ssword") {
			t.Fatalf("buildSiteFetchHTTPClient(%q) must not leak proxy credentials: %v", bad, err)
		}
	}

	// 端到端 executeSiteFetch 同样必须 fail-closed 且零直连命中
	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {
				ID:       1,
				Name:     "ProxyTest",
				Domain:   strings.TrimPrefix(targetSrv.URL, "http://"),
				URL:      targetSrv.URL,
				Enabled:  true,
				Proxy:    true,
				ProxyURL: "http://secretuser:p#ssword@127.0.0.1:7890",
			},
		},
	}
	if _, err := executeSiteFetch(ctx, provider, pluginsdk.SiteFetchRequest{
		SiteID: 1,
		URL:    "/probe",
	}); err == nil {
		t.Fatal("executeSiteFetch expected error on malformed ProxyURL, got nil")
	} else if strings.Contains(err.Error(), "secretuser") || strings.Contains(err.Error(), "p#ssword") {
		t.Fatalf("executeSiteFetch must not leak proxy credentials: %v", err)
	}

	if directHits.Load() != 0 {
		t.Fatalf("malformed ProxyURL must never fail-open direct to target, got directHits=%d", directHits.Load())
	}

	// 合法代理（http/https/socks5/socks5h 与 %23 编码密码）正常生效
	validProxies := []string{
		"http://user:p%23ss@proxy.example.test:7890",
		"https://proxy.example.test:8443",
		"socks5://user:pass@proxy.example.test:1080",
		"socks5h://proxy.example.test:1081",
	}
	for _, good := range validProxies {
		cli, closeIdle := buildSiteFetchHTTPClient(3*time.Second, &SiteFetchProfile{
			Proxy:    true,
			ProxyURL: good,
		}, nil)
		if closeIdle != nil {
			defer closeIdle()
		}
		tr, ok := cli.Transport.(*http.Transport)
		if !ok || tr == nil || tr.Proxy == nil {
			t.Fatalf("valid proxy %q expected *http.Transport with Proxy func", good)
		}
		probeReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/ok", nil)
		if pu, perr := tr.Proxy(probeReq); perr != nil || pu == nil {
			t.Fatalf("valid proxy %q failed unexpectedly: pu=%v err=%v", good, pu, perr)
		}
	}

	// 空 ProxyURL 保持合法直连（测试模式下可直连 targetSrv）
	cliDirect, closeDirect := buildSiteFetchHTTPClient(3*time.Second, &SiteFetchProfile{
		Proxy:    true,
		ProxyURL: "",
	}, nil)
	if closeDirect != nil {
		defer closeDirect()
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, targetSrv.URL+"/direct-ok", nil)
	resp, err := cliDirect.Do(req)
	if err != nil {
		t.Fatalf("empty ProxyURL should allow direct connection in test mode, got err=%v", err)
	}
	resp.Body.Close()
	if directHits.Load() != 1 {
		t.Fatalf("expected directHits=1 on empty ProxyURL, got %d", directHits.Load())
	}
}
