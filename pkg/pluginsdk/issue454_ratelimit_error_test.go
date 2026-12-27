package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestIssue454_HostClientRateLimit429Parsing(t *testing.T) {
	t.Run("structured JSON retry_after and Retry-After header", func(t *testing.T) {
		sockPath, cleanup := startMockHostUDS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(HostRateLimitErrorResponse{
				Success:    false,
				Code:       HostErrorCodeRateLimited,
				Message:    "触发站点最小请求间隔流控，请在 45 秒后重试",
				RetryAfter: 45,
			})
		}))
		defer cleanup()
		cli := NewHostClient(sockPath, "mock-sdk-token")

		_, err := cli.SiteFetch(context.Background(), SiteFetchRequest{SiteID: 1, URL: "/details.php"})
		if err == nil {
			t.Fatal("expected error for HTTP 429, got nil")
		}
		if !errors.Is(err, ErrRateLimited) || !IsRateLimited(err) {
			t.Fatalf("expected ErrRateLimited / IsRateLimited=true, got: %v", err)
		}
		if !IsHostStatus(err, http.StatusTooManyRequests) {
			t.Fatalf("expected IsHostStatus(err, 429)=true, got false: %v", err)
		}
		if IsUnsupportedCapability(err) {
			t.Fatalf("HTTP 429 must not match IsUnsupportedCapability: %v", err)
		}
		if got := RateLimitRetryAfter(err); got != 45*time.Second {
			t.Fatalf("expected RetryAfter=45s, got %v", got)
		}
		var rlErr *HostRateLimitError
		if !errors.As(err, &rlErr) || rlErr == nil {
			t.Fatalf("expected errors.As(*HostRateLimitError), got: %v", err)
		}
		if rlErr.StatusCode != http.StatusTooManyRequests || rlErr.Code != HostErrorCodeRateLimited || rlErr.RetryAfter != 45*time.Second {
			t.Fatalf("unexpected HostRateLimitError fields: %+v", rlErr)
		}
	})

	t.Run("fallback to HTTP Retry-After integer header on FetchSiteTorrent", func(t *testing.T) {
		sockPath, cleanup := startMockHostUDS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(APIResponse{
				Success: false,
				Message: "站点处于 HTTP 429 限流冷却中",
			})
		}))
		defer cleanup()
		cli := NewHostClient(sockPath, "mock-sdk-token")

		_, err := cli.FetchSiteTorrent(context.Background(), SiteFetchTorrentRequest{SiteID: 2, TorrentID: "123"})
		if !IsRateLimited(err) || !IsHostStatus(err, http.StatusTooManyRequests) {
			t.Fatalf("expected IsRateLimited + 429, got: %v", err)
		}
		if got := RateLimitRetryAfter(err); got != 120*time.Second {
			t.Fatalf("expected header fallback RetryAfter=120s, got %v", got)
		}
	})

	t.Run("fallback to HTTP-Date Retry-After header and plain text body", func(t *testing.T) {
		sockPath, cleanup := startMockHostUDS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			future := time.Now().UTC().Add(30 * time.Second).Format(http.TimeFormat)
			w.Header().Set("Retry-After", future)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("too many requests"))
		}))
		defer cleanup()
		cli := NewHostClient(sockPath, "mock-sdk-token")

		_, err := cli.SiteFetch(context.Background(), SiteFetchRequest{SiteID: 3, URL: "/index.php"})
		if !IsRateLimited(err) {
			t.Fatalf("expected IsRateLimited=true for plain text 429, got: %v", err)
		}
		got := RateLimitRetryAfter(err)
		if got < 25*time.Second || got > 35*time.Second {
			t.Fatalf("expected HTTP-Date RetryAfter around 30s, got %v", got)
		}
	})

	t.Run("non-rate-limit errors return false and zero RetryAfter", func(t *testing.T) {
		if IsRateLimited(nil) || RateLimitRetryAfter(nil) != 0 {
			t.Fatal("nil error must not match rate limit helpers")
		}
		plain := errors.New("other error")
		if IsRateLimited(plain) || RateLimitRetryAfter(plain) != 0 {
			t.Fatal("plain error must not match rate limit helpers")
		}
	})
}
