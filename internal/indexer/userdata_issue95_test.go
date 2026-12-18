package indexer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestIsAuthFailedError_Classification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "url.Error with cat401 and deadline exceeded",
			err: &url.Error{
				Op:  "Get",
				URL: "https://tracker.example.com/torrentrss.php?cat401=1&cat402=1&passkey=test_passkey_placeholder",
				Err: context.DeadlineExceeded,
			},
			want: false,
		},
		{
			name: "url.Error with cat403 and EOF",
			err: &url.Error{
				Op:  "Get",
				URL: "https://tracker.example.com/torrentrss.php?cat403=1&passkey=test_passkey_placeholder",
				Err: io.EOF,
			},
			want: false,
		},
		{
			name: "plain text containing url query cat401",
			err:  errors.New(`Get "https://tracker.example.com/torrentrss.php?cat401=1&cat403=1": dial tcp timeout`),
			want: false,
		},
		{
			name: "HTTPStatusError 502",
			err:  &HTTPStatusError{StatusCode: http.StatusBadGateway, Message: "站点返回异常状态码（HTTP 502）"},
			want: false,
		},
		{
			name: "HTTPStatusError 500",
			err:  &HTTPStatusError{StatusCode: http.StatusInternalServerError, Message: "站点返回异常状态码（HTTP 500）"},
			want: false,
		},
		{
			name: "HTTPStatusError 404",
			err:  &HTTPStatusError{StatusCode: http.StatusNotFound, Message: "站点返回异常状态码（HTTP 404）"},
			want: false,
		},
		{
			name: "HTTPStatusError 429",
			err:  &HTTPStatusError{StatusCode: http.StatusTooManyRequests, Message: "站点返回异常状态码（HTTP 429）"},
			want: false,
		},
		{
			name: "HTTPStatusError 401",
			err:  &HTTPStatusError{StatusCode: http.StatusUnauthorized, Message: "站点鉴权失效（HTTP 401）"},
			want: true,
		},
		{
			name: "HTTPStatusError 403",
			err:  &HTTPStatusError{StatusCode: http.StatusForbidden, Message: "站点鉴权失效（HTTP 403）"},
			want: true,
		},
		{
			name: "wrapped HTTPStatusError 401",
			err:  fmt.Errorf("fetch failed: %w", &HTTPStatusError{StatusCode: http.StatusUnauthorized, Message: "HTTP 401"}),
			want: true,
		},
		{
			name: "cloudflare challenge 403",
			err:  errors.New("站点返回 Cloudflare 质询（HTTP 403）"),
			want: false,
		},
		{
			name: "login required message",
			err:  errors.New("站点返回登录页，Cookie 可能已失效"),
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAuthFailedError(tc.err); got != tc.want {
				t.Fatalf("IsAuthFailedError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestUserDataEngine_Issue95_StatusAndTimeoutClassification(t *testing.T) {
	ctx := context.Background()

	t.Run("non-auth status codes do not set AuthFailed", func(t *testing.T) {
		for _, code := range []int{
			http.StatusBadGateway,
			http.StatusInternalServerError,
			http.StatusServiceUnavailable,
			http.StatusNotFound,
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(code)
				_, _ = w.Write([]byte("upstream error"))
			}))

			eng := NewUserDataEngine(srv.Client())
			site := &ResolvedSite{
				Def: SiteDefinition{
					Domain: "site-a.example.com",
					Name:   "TestSite",
					Schema: "NexusPhp",
				},
				Runtime: RuntimeSiteConfig{
					ID:     1,
					Name:   "TestSite",
					Domain: "site-a.example.com",
					URL:    srv.URL,
					Cookie: "uid=test_cookie_placeholder",
				},
			}
			ud, err := eng.FetchAndParseWithClient(ctx, srv.Client(), site)
			srv.Close()

			if err == nil {
				t.Fatalf("HTTP %d 应返回错误", code)
			}
			if ud == nil {
				t.Fatalf("HTTP %d 应返回带 ErrMsg 的 SiteUserData", code)
			}
			if ud.AuthFailed {
				t.Fatalf("HTTP %d 不应标记 AuthFailed=true", code)
			}
			if IsAuthFailedError(err) {
				t.Fatalf("HTTP %d 的错误不应被 IsAuthFailedError 判为 true: %v", code, err)
			}
		}
	})

	t.Run("timeout does not trigger AuthFailed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(150 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		cli := &http.Client{Timeout: 30 * time.Millisecond}
		eng := NewUserDataEngine(cli)
		site := &ResolvedSite{
			Def: SiteDefinition{
				Domain: "site-b.example.com",
				Name:   "TestSiteTimeout",
				Schema: "NexusPhp",
			},
			Runtime: RuntimeSiteConfig{
				ID:     2,
				Name:   "TestSiteTimeout",
				Domain: "site-b.example.com",
				URL:    srv.URL,
				Cookie: "uid=test_cookie_placeholder",
			},
		}
		_, err := eng.FetchAndParseWithClient(ctx, cli, site)
		if err == nil {
			t.Fatal("超时请求应返回错误")
		}
		if IsAuthFailedError(err) {
			t.Fatalf("超时错误不应被判为 AuthFailed: %v", err)
		}
	})

	t.Run("401 403 and login redirects mark AuthFailed", func(t *testing.T) {
		cases := []struct {
			name    string
			handler http.HandlerFunc
		}{
			{
				name: "HTTP 401",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusUnauthorized)
				},
			},
			{
				name: "HTTP 403",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusForbidden)
				},
			},
			{
				name: "302 redirect to login.php",
				handler: func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/login.php" {
						w.Header().Set("Content-Type", "text/html; charset=utf-8")
						_, _ = w.Write([]byte(`<html><body><form action="takelogin.php"><input name="username"/><input type="password"/></form></body></html>`))
						return
					}
					http.Redirect(w, r, "/login.php", http.StatusFound)
				},
			},
			{
				name: "login form HTML on 200",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					_, _ = w.Write([]byte(`<html><head><title>Login</title></head><body><form action="takelogin.php"><input name="username"/><input type="password"/></form></body></html>`))
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(tc.handler)
				defer srv.Close()

				eng := NewUserDataEngine(srv.Client())
				site := &ResolvedSite{
					Def: SiteDefinition{
						Domain: "auth-fail.example.com",
						Name:   "TestAuthFail",
						Schema: "NexusPhp",
					},
					Runtime: RuntimeSiteConfig{
						ID:     3,
						Name:   "TestAuthFail",
						Domain: "auth-fail.example.com",
						URL:    srv.URL,
						Cookie: "uid=test_cookie_placeholder",
					},
				}
				ud, err := eng.FetchAndParseWithClient(ctx, srv.Client(), site)
				if err == nil {
					t.Fatalf("%s 应返回错误", tc.name)
				}
				if ud == nil || !ud.AuthFailed {
					t.Fatalf("%s 应标记 ud.AuthFailed=true，实际 ud=%+v", tc.name, ud)
				}
				if !IsAuthFailedError(err) {
					t.Fatalf("%s 的错误应被 IsAuthFailedError 判为 true: %v", tc.name, err)
				}
			})
		}
	})
}
