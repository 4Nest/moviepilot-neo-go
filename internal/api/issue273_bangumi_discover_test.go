package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

type issue273RoundTripFunc func(*http.Request) (*http.Response, error)

func (f issue273RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDiscoverBangumiErrorResponseDistinguishesTimeoutAndSanitizesCredentials(t *testing.T) {
	t.Run("上游超时返回502并清晰标注请求超时", func(t *testing.T) {
		release := make(chan struct{})
		bgmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			bgmSrv.Close()
		}()

		bgmCli := metadata.NewBangumiClient(metadata.BangumiConfig{
			BaseURL:    bgmSrv.URL,
			HTTPClient: &http.Client{Timeout: 35 * time.Millisecond},
		})
		agg := metadata.NewAggregator(metadata.AggregatorConfig{Bangumi: bgmCli})
		defer agg.Close()

		env := newGroup5Env(t, func(d *api.Dependencies, _ string) {
			d.Metadata = agg
		})

		req, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/discover/bangumi?type=2&sort=rank&page=1", nil)
		req.Header.Set("Authorization", "Bearer "+env.adminJWT)
		resp, err := env.ts.Client().Do(req)
		if err != nil {
			t.Fatalf("请求 /api/v1/discover/bangumi 失败: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("期望 HTTP 502，实际=%d", resp.StatusCode)
		}
		var body struct {
			Detail string `json:"detail"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("解析响应 JSON 失败: %v", err)
		}
		if !strings.Contains(body.Detail, "请求超时") || !strings.Contains(body.Detail, "/v0/subjects") {
			t.Fatalf("502 detail 应明确区分请求超时并包含接口路径，实际=%q", body.Detail)
		}
	})

	t.Run("代理异常响应不泄露代理账密与敏感query且标注代理异常", func(t *testing.T) {
		bgmCli := metadata.NewBangumiClient(metadata.BangumiConfig{
			BaseURL: "https://api.bgm.example",
			HTTPClient: &http.Client{
				Transport: issue273RoundTripFunc(func(r *http.Request) (*http.Response, error) {
					return nil, &url.Error{
						Op:  "Get",
						URL: "https://u_secret:p_secret@api.bgm.example/calendar?access_token=tk_secret",
						Err: fmt.Errorf("proxyconnect tcp: http://px_user:px_pass@proxy.example.test:7890: connection refused"),
					}
				}),
			},
		})
		agg := metadata.NewAggregator(metadata.AggregatorConfig{Bangumi: bgmCli})
		defer agg.Close()

		env := newGroup5Env(t, func(d *api.Dependencies, _ string) {
			d.Metadata = agg
		})

		req, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/bangumi/calendar", nil)
		req.Header.Set("Authorization", "Bearer "+env.adminJWT)
		resp, err := env.ts.Client().Do(req)
		if err != nil {
			t.Fatalf("请求 /api/v1/bangumi/calendar 失败: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("期望 HTTP 502，实际=%d", resp.StatusCode)
		}
		var body struct {
			Detail string `json:"detail"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("解析响应 JSON 失败: %v", err)
		}
		if !strings.Contains(body.Detail, "代理异常") {
			t.Fatalf("502 detail 应明确标注代理异常，实际=%q", body.Detail)
		}
		for _, secret := range []string{"u_secret", "p_secret", "tk_secret", "px_user", "px_pass"} {
			if strings.Contains(body.Detail, secret) {
				t.Fatalf("API 响应泄露敏感凭据 %q: %s", secret, body.Detail)
			}
		}
	})
}
