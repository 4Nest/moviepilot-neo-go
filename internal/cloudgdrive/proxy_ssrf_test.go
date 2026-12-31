package cloudgdrive

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestCloudGDrive_ProxyFailClosed_HostWhitelist_WorkerSSRF(t *testing.T) {
	ctx := context.Background()

	// 1. 域名白名单：支持受信任根域、子域、尾随点 FQDN，严格拒绝仿冒域名与注入
	for _, okHost := range []string{
		"googleapis.com",
		"www.googleapis.com",
		"www.googleapis.com.",
		"oauth2.googleapis.com",
		"lh3.googleusercontent.com",
		"googleusercontent.com",
	} {
		if !IsAllowedGoogleHost(okHost) {
			t.Fatalf("expected allowed Google host: %s", okHost)
		}
	}
	for _, badHost := range []string{
		"evil.example.com",
		"fakegoogleapis.com",
		"evil.com@www.googleapis.com",
		"127.0.0.1",
	} {
		if IsAllowedGoogleHost(badHost) {
			t.Fatalf("expected untrusted host rejected: %s", badHost)
		}
	}

	// 2. 代理 Fail-Closed：当 inherit 继承非法 PROXY_HOST 或 custom 代理非法时，绝不静默降级直连
	var directHit atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHit.Add(1)
		w.WriteHeader(http.StatusOK)
		if strings.HasPrefix(r.URL.Path, "/drive/v3/files/") {
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			_, _ = w.Write([]byte(`{"id":"` + fid + `","name":"movie.mkv","mimeType":"video/x-matroska","size":"1024"}`))
			return
		}
		_, _ = w.Write([]byte(`{"user":{"emailAddress":"ok@example.com"},"storageQuota":{"limit":"100","usage":"10"}}`))
	}))
	defer srv.Close()

	var globalProxy atomic.Value
	globalProxy.Store("ftp://bad-proxy.invalid:1234")
	cli := NewClient(Config{
		APIBaseURL:   srv.URL,
		AllowAnyHost: true,
		APIQPS:       -1,
		GlobalProxyProvider: func(context.Context) string {
			v, _ := globalProxy.Load().(string)
			return v
		},
	})
	cli.SyncCredential(Credential{
		AuthMode:    AuthModeOAuth2,
		AccessToken: "at-proxy-test",
		TokenExpiry: time.Now().Add(time.Hour).Unix(),
		ProxyMode:   ProxyModeInherit,
	})
	if _, err := cli.Quota(ctx); !errors.Is(err, ErrInvalidProxy) {
		t.Fatalf("inherit mode with invalid global PROXY_HOST must fail-closed with ErrInvalidProxy, got %v", err)
	}
	if directHit.Load() != 0 {
		t.Fatal("Fail-Closed violated: invalid proxy fell back to direct request")
	}

	// 切换到 ProxyModeDirect 显式直连后应正常放行
	cli.SyncCredential(Credential{
		AuthMode:    AuthModeOAuth2,
		AccessToken: "at-proxy-test",
		TokenExpiry: time.Now().Add(time.Hour).Unix(),
		ProxyMode:   ProxyModeDirect,
	})
	if q, err := cli.Quota(ctx); err != nil || q.UserEmail != "ok@example.com" {
		t.Fatalf("direct mode should succeed, q=%+v err=%v", q, err)
	}

	// 全局 PROXY_HOST 热清空并恢复 inherit 模式也应正常放行
	globalProxy.Store("")
	cli.InvalidateProxyTransport()
	cli.SyncCredential(Credential{
		AuthMode:    AuthModeOAuth2,
		AccessToken: "at-proxy-test",
		TokenExpiry: time.Now().Add(time.Hour).Unix(),
		ProxyMode:   ProxyModeInherit,
	})
	if _, err := cli.Quota(ctx); err != nil {
		t.Fatalf("inherit mode after clearing PROXY_HOST should succeed, err=%v", err)
	}

	// 3. CK-05 外部 Worker 302 模板校验与多 IP 全量 SSRF 预检
	if err := ValidateWorkerURLTemplate("http://worker.example.com/{file_id}", false); err == nil {
		t.Fatal("non-https worker template must be rejected")
	}
	if err := ValidateWorkerURLTemplate("https://169.254.169.254/{file_id}", false); err == nil {
		t.Fatal("metadata IP worker template must be rejected")
	}
	// 多 IP 解析中首 IP 为公网、次 IP 为 169.254.169.254，必须整域名拒绝
	errSSRF := ValidateWorkerResolvedIPs(ctx, "https://multi.worker.example/{file_id}?sig={sig}&exp={exp}", func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("1.1.1.1"), net.ParseIP("169.254.169.254")}, nil
	})
	if errSSRF == nil || !strings.Contains(errSSRF.Error(), "169.254.169.254") {
		t.Fatalf("CK-05: multi-IP DNS containing link-local IP must be rejected, got %v", errSSRF)
	}

	// 合法 Worker 302 模式签发带 HMAC 签名 URL（ProxyStream=false）
	cli.SyncCredential(Credential{
		AuthMode:          AuthModeOAuth2,
		AccessToken:       "at-worker",
		TokenExpiry:       time.Now().Add(time.Hour).Unix(),
		DeliveryMode:      DeliveryModeWorker302,
		WorkerURLTemplate: "https://gd.worker.example/d/{file_id}/{name}?exp={exp}&sig={sig}",
		WorkerSignSecret:  "secret-hmac-key",
	})
	wLink, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "fid-worker-1"})
	if err != nil || wLink.ProxyStream || !strings.Contains(wLink.URL, "sig=") || !strings.Contains(wLink.URL, "fid-worker-1") {
		t.Fatalf("unexpected worker_302 link: %+v err=%v", wLink, err)
	}
}
