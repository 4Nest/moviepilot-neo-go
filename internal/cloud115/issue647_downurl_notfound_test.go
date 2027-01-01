package cloud115

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue647_ResolveDirectLink_DualChannelErrorClassification(t *testing.T) {
	newClientWithServer := func(t *testing.T, handler http.HandlerFunc, withCookie bool) *Client {
		t.Helper()
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)

		cfg := Config{
			StorageSlug:          "u115",
			OpenAPIBaseURL:       srv.URL,
			ChromeDownURLBaseURL: srv.URL,
			PassportBaseURL:      srv.URL,
			WebAPIBaseURL:        srv.URL,
			ChannelPriority:      PriorityOpenAPIFirst,
			APIQPS:               100,
			DownURLQPS:           100,
			OpenAPI: OpenAPICredential{
				AccessToken: "tok_test",
				ExpiresIn:   3600,
				RefreshTime: time.Now().Unix(),
			},
		}
		if withCookie {
			cfg.Cookies = []CookieCredential{{
				ID:     "ck1",
				App:    AppWeb,
				Cookie: "UID=1_A1_1; CID=test; SEID=test",
			}}
		}
		cli := NewClient(cfg)
		t.Cleanup(cli.Close)
		return cli
	}

	t.Run("dual_channel_all_not_found_430004_50015_70005", func(t *testing.T) {
		cli := newClientWithServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/open/ufile/downurl":
				_, _ = w.Write([]byte(`{"state":false,"code":430004,"message":"文件（夹）不存在或已删除。"}`))
			case "/app/chrome/downurl":
				_, _ = w.Write([]byte(`{"state":false,"errno":50015,"msg":"文件不存在或已删除。"}`))
			case "/files/download":
				_, _ = w.Write([]byte(`{"state":false,"code":70005,"error":"文件不存在或已删除"}`))
			default:
				http.NotFound(w, r)
			}
		}, true)

		_, err := cli.ResolveDirectLink(context.Background(), domain.CloudLinkRequest{
			StorageSlug: "u115",
			PickCode:    "pc_missing",
			Priority:    domain.QoSP0Realtime,
		})
		if err == nil {
			t.Fatal("expected error when both channels report file deleted")
		}
		if !domain.IsCloudFileNotFound(err) {
			t.Fatalf("expected domain.IsCloudFileNotFound=true, got false; err=%v", err)
		}
		var apiErr *OpenAPIError
		if !errors.As(err, &apiErr) || apiErr.Code != 430004 {
			t.Fatalf("expected wrapped OpenAPIError code=430004 preserved, got err=%v", err)
		}
		for _, want := range []string{"code=430004", "code=50015", "code=70005"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("expected combined error to contain %q, got %q", want, err.Error())
			}
		}
	})

	t.Run("openapi_only_430004_is_not_found", func(t *testing.T) {
		cli := newClientWithServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"state":false,"code":430004,"message":"文件（夹）不存在或已删除。"}`))
		}, false)

		_, err := cli.ResolveDirectLink(context.Background(), domain.CloudLinkRequest{
			StorageSlug: "u115",
			PickCode:    "pc_missing_oa",
			Priority:    domain.QoSP0Realtime,
		})
		if err == nil || !domain.IsCloudFileNotFound(err) {
			t.Fatalf("expected OpenAPI-only 430004 to be classified as not-found, err=%v", err)
		}
	})

	t.Run("openapi_430004_plus_cookie_429_is_not_classified_as_404", func(t *testing.T) {
		cli := newClientWithServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/open/ufile/downurl":
				_, _ = w.Write([]byte(`{"state":false,"code":430004,"message":"文件（夹）不存在或已删除。"}`))
			case "/app/chrome/downurl":
				w.WriteHeader(http.StatusTooManyRequests)
			default:
				http.NotFound(w, r)
			}
		}, true)

		_, err := cli.ResolveDirectLink(context.Background(), domain.CloudLinkRequest{
			StorageSlug: "u115",
			PickCode:    "pc_mixed_429",
			Priority:    domain.QoSP0Realtime,
		})
		if err == nil {
			t.Fatal("expected error")
		}
		if domain.IsCloudFileNotFound(err) {
			t.Fatalf("mixed 430004 + cookie 429 must NOT be classified as permanent not-found, err=%v", err)
		}
	})

	t.Run("openapi_430004_plus_cookie_webapi_502_is_not_classified_as_404", func(t *testing.T) {
		cli := newClientWithServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/open/ufile/downurl":
				_, _ = w.Write([]byte(`{"state":false,"code":430004,"message":"文件（夹）不存在或已删除。"}`))
			case "/app/chrome/downurl":
				_, _ = w.Write([]byte(`{"state":false,"errno":50015,"msg":"文件不存在或已删除。"}`))
			case "/files/download":
				w.WriteHeader(http.StatusBadGateway)
			default:
				http.NotFound(w, r)
			}
		}, true)

		_, err := cli.ResolveDirectLink(context.Background(), domain.CloudLinkRequest{
			StorageSlug: "u115",
			PickCode:    "pc_mixed_502",
			Priority:    domain.QoSP0Realtime,
		})
		if err == nil {
			t.Fatal("expected error")
		}
		if domain.IsCloudFileNotFound(err) {
			t.Fatalf("mixed 430004 + proapi 50015 + webapi 502 must NOT be classified as permanent not-found, err=%v", err)
		}
	})
}
