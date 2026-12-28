package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

func TestIssue486_NetFetchResponseTooLargeError(t *testing.T) {
	t.Run("structured 502 response_too_large wraps ErrResponseTooLarge", func(t *testing.T) {
		sockPath, cleanup := startMockHostUDS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(APIResponse{
				Success: false,
				Code:    HostErrorCodeResponseTooLarge,
				Message: "外网响应体超过最大限制 (8 MiB)",
			})
		}))
		defer cleanup()
		cli := NewHostClient(sockPath, "mock-sdk-token")

		resp, err := cli.NetFetch(context.Background(), NetFetchRequest{
			Method: http.MethodGet,
			URL:    "https://example.invalid/large",
		})
		if err == nil || resp != nil {
			t.Fatalf("expected ErrResponseTooLarge, got resp=%+v err=%v", resp, err)
		}
		if !errors.Is(err, ErrResponseTooLarge) || !IsResponseTooLarge(err) {
			t.Fatalf("expected errors.Is(err, ErrResponseTooLarge) and IsResponseTooLarge(err)=true, got: %v", err)
		}
		if !IsHostStatus(err, http.StatusBadGateway) {
			t.Fatalf("expected IsHostStatus(err, 502)=true, got: %v", err)
		}
		if IsUnsupportedCapability(err) || IsRateLimited(err) || errors.Is(err, ErrForbidden) {
			t.Fatalf("ErrResponseTooLarge must not match unrelated sentinel errors: %v", err)
		}
	})

	t.Run("case-insensitive code still matches ErrResponseTooLarge", func(t *testing.T) {
		sockPath, cleanup := startMockHostUDS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(APIResponse{
				Success: false,
				Code:    "RESPONSE_TOO_LARGE",
				Message: "upstream body exceeded limit",
			})
		}))
		defer cleanup()
		cli := NewHostClient(sockPath, "mock-sdk-token")

		_, err := cli.NetFetch(context.Background(), NetFetchRequest{URL: "https://example.invalid/large"})
		if !errors.Is(err, ErrResponseTooLarge) || !IsResponseTooLarge(err) {
			t.Fatalf("expected case-insensitive response_too_large to match ErrResponseTooLarge, got: %v", err)
		}
	})

	t.Run("ordinary 502 and 413 without response_too_large code do not match ErrResponseTooLarge", func(t *testing.T) {
		cases := []struct {
			name   string
			status int
			body   APIResponse
		}{
			{
				name:   "plain_502",
				status: http.StatusBadGateway,
				body:   APIResponse{Success: false, Message: "upstream connection reset"},
			},
			{
				name:   "request_entity_too_large_413_without_code",
				status: http.StatusRequestEntityTooLarge,
				body:   APIResponse{Success: false, Message: "request body exceeds limit"},
			},
			{
				name:   "internal_server_error_500",
				status: http.StatusInternalServerError,
				body:   APIResponse{Success: false, Code: "internal_error", Message: "boom"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sockPath, cleanup := startMockHostUDS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(tc.body)
				}))
				defer cleanup()
				cli := NewHostClient(sockPath, "mock-sdk-token")

				_, err := cli.NetFetch(context.Background(), NetFetchRequest{URL: "https://example.invalid/err"})
				if err == nil {
					t.Fatalf("expected error for HTTP %d, got nil", tc.status)
				}
				if errors.Is(err, ErrResponseTooLarge) || IsResponseTooLarge(err) {
					t.Fatalf("HTTP %d (%s) must not match ErrResponseTooLarge, got: %v", tc.status, tc.name, err)
				}
				if !IsHostStatus(err, tc.status) {
					t.Fatalf("expected IsHostStatus(err, %d)=true, got: %v", tc.status, err)
				}
			})
		}
	})

	t.Run("nil and plain errors do not match IsResponseTooLarge", func(t *testing.T) {
		if IsResponseTooLarge(nil) {
			t.Fatal("nil error must not match IsResponseTooLarge")
		}
		if IsResponseTooLarge(errors.New("plain error")) {
			t.Fatal("plain error must not match IsResponseTooLarge")
		}
	})
}
