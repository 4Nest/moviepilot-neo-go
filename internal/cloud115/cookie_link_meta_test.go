package cloud115

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func newCookieLinkTestClient(t *testing.T, app CookieChannelApp, bodyProAPI, bodyWebAPI string) (*Client, *atomic.Int32, func()) {
	t.Helper()
	var webCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app/chrome/downurl":
			_, _ = w.Write([]byte(bodyProAPI))
		case "/files/download":
			webCalls.Add(1)
			_, _ = w.Write([]byte(bodyWebAPI))
		default:
			http.NotFound(w, r)
		}
	}))
	cli := NewClient(Config{
		StorageSlug:          "u115",
		OpenAPIBaseURL:       srv.URL,
		ChromeDownURLBaseURL: srv.URL,
		PassportBaseURL:      srv.URL,
		WebAPIBaseURL:        srv.URL,
		ChannelPriority:      PriorityCookieOnly,
		APIQPS:               100,
		DownURLQPS:           100,
		Cookies: []CookieCredential{{
			ID:     "ck-test",
			App:    app,
			Cookie: "UID=1001_I1_1; CID=cid; SEID=seid;",
		}},
	})
	return cli, &webCalls, func() {
		cli.Close()
		srv.Close()
	}
}

func TestResolveViaCookieCombinesProAPIAndWebAPIErrors(t *testing.T) {
	cli, webCalls, cleanup := newCookieLinkTestClient(t, AppTV,
		`{"state":false,"code":50028,"error":"proapi 临时失败"}`,
		`{"state":false,"code":911,"error":"账号异常，请登录手机App验证激活。"}`,
	)
	defer cleanup()

	_, err := cli.ResolveDirectLink(context.Background(), domain.CloudLinkRequest{
		StorageSlug: "u115",
		PickCode:    "pc-diagnose",
		Priority:    domain.QoSP0Realtime,
	})
	if err == nil {
		t.Fatal("期望直链解析失败")
	}
	msg := err.Error()
	for _, want := range []string{"proapi", "proapi 临时失败", "code=50028", "webapi", "code=911", "账号异常"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("错误信息应保留双通道详情，缺少 %q: %s", want, msg)
		}
	}
	if webCalls.Load() != 1 {
		t.Fatalf("期望回退 webapi 1 次，实际 %d", webCalls.Load())
	}
	if cli.GuardState(context.Background(), "u115").Risk911 {
		t.Fatal("tv Cookie 在 webapi 回退返回 911 时不应触发全局 911 冻结")
	}
}

func TestResolveViaCookieWebAPI911TripsGuardForWebCookie(t *testing.T) {
	cli, webCalls, cleanup := newCookieLinkTestClient(t, AppWeb,
		`{"state":false,"code":50028,"error":"proapi 临时失败"}`,
		`{"state":false,"code":911,"error":"账号异常，请登录手机App验证激活。"}`,
	)
	defer cleanup()

	_, err := cli.ResolveDirectLink(context.Background(), domain.CloudLinkRequest{
		StorageSlug: "u115",
		PickCode:    "pc-diagnose",
		Priority:    domain.QoSP0Realtime,
	})
	if err == nil {
		t.Fatal("期望直链解析失败")
	}
	if webCalls.Load() != 1 {
		t.Fatalf("web Cookie 应走 webapi 回退 1 次，实际 %d", webCalls.Load())
	}
	if !cli.GuardState(context.Background(), "u115").Risk911 {
		t.Fatal("web Cookie 的 webapi 911 应触发全局 911 风控")
	}
}

func TestResolveViaCookieProAPI911StopsBeforeWebAPIFallback(t *testing.T) {
	cli, webCalls, cleanup := newCookieLinkTestClient(t, AppTV,
		`{"state":false,"code":911,"error":"账号异常，请登录手机App验证激活。"}`,
		`{"state":false,"code":911,"error":"账号异常，请登录手机App验证激活。"}`,
	)
	defer cleanup()

	_, err := cli.ResolveDirectLink(context.Background(), domain.CloudLinkRequest{
		StorageSlug: "u115",
		PickCode:    "pc-diagnose",
		Priority:    domain.QoSP0Realtime,
	})
	if err == nil {
		t.Fatal("期望直链解析失败")
	}
	if !strings.Contains(err.Error(), "触发 115 风控") {
		t.Fatalf("错误信息应标明 proapi 911 风控: %s", err.Error())
	}
	if webCalls.Load() != 0 {
		t.Fatalf("proapi 911 后不应再调用 webapi，实际 %d 次", webCalls.Load())
	}
	if !cli.GuardState(context.Background(), "u115").Risk911 {
		t.Fatal("proapi 911 应触发全局 911 风控")
	}
}
