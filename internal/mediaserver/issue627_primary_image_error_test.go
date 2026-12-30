package mediaserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestIssue627_SetLibraryPrimaryImageErrors(t *testing.T) {
	for _, serverType := range []string{ServerTypeEmby, ServerTypeJellyfin} {
		t.Run(serverType, func(t *testing.T) {
			prefix := "/emby"
			if serverType == ServerTypeJellyfin {
				prefix = ""
			}
			const (
				apiKey        = "secret-emby-token-627"
				upstreamLeak  = "SENSITIVE_UPSTREAM_BODY_SECRET_627"
				internalHost  = "emby-internal.example.test"
			)

			var (
				uploadStatus atomic.Int32
				uploadCalls  atomic.Int32
			)
			uploadStatus.Store(http.StatusRequestEntityTooLarge)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == prefix+"/Items/lib-1/Images/Primary" {
					uploadCalls.Add(1)
					w.WriteHeader(int(uploadStatus.Load()))
					_, _ = w.Write([]byte(upstreamLeak))
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()

			newClient := func(host string) *EmbyJellyfinClient {
				cfg := ServerConfig{Name: "ms-" + serverType, Type: serverType, Host: host, APIKey: apiKey, Enabled: true}
				if serverType == ServerTypeEmby {
					return NewEmbyClient(cfg)
				}
				return NewJellyfinClient(cfg)
			}

			t.Run("upstream_413_preserves_status_and_wraps_ErrImageTooLarge", func(t *testing.T) {
				uploadStatus.Store(http.StatusRequestEntityTooLarge)
				cli := newClient(srv.URL)

				err := cli.SetLibraryPrimaryImage(context.Background(), "lib-1", testSampleJPEG, "image/jpeg")
				if err == nil {
					t.Fatal("expected error for upstream 413, got nil")
				}
				var statusErr *UpstreamStatusError
				if !errors.As(err, &statusErr) {
					t.Fatalf("expected *UpstreamStatusError, got %T (%v)", err, err)
				}
				if statusErr.StatusCode != http.StatusRequestEntityTooLarge {
					t.Fatalf("statusErr.StatusCode=%d, want 413", statusErr.StatusCode)
				}
				if !errors.Is(err, ErrImageTooLarge) {
					t.Fatalf("upstream 413 should match ErrImageTooLarge, got=%v", err)
				}
				if !strings.Contains(err.Error(), "HTTP 413") {
					t.Fatalf("error message should include HTTP 413, got=%q", err.Error())
				}
				for _, secret := range []string{upstreamLeak, apiKey, srv.URL} {
					if strings.Contains(err.Error(), secret) {
						t.Fatalf("error message leaked sensitive data %q: %q", secret, err.Error())
					}
				}
			})

			for _, code := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusInternalServerError, http.StatusServiceUnavailable} {
				t.Run(fmt.Sprintf("upstream_%d_preserves_status_without_ErrImageTooLarge", code), func(t *testing.T) {
					uploadStatus.Store(int32(code))
					cli := newClient(srv.URL)

					err := cli.SetLibraryPrimaryImage(context.Background(), "lib-1", testSamplePNG, "image/png")
					if err == nil {
						t.Fatalf("expected error for upstream %d, got nil", code)
					}
					var statusErr *UpstreamStatusError
					if !errors.As(err, &statusErr) {
						t.Fatalf("expected *UpstreamStatusError, got %T (%v)", err, err)
					}
					if statusErr.StatusCode != code {
						t.Fatalf("statusErr.StatusCode=%d, want %d", statusErr.StatusCode, code)
					}
					if errors.Is(err, ErrImageTooLarge) {
						t.Fatalf("upstream %d must not match ErrImageTooLarge, got=%v", code, err)
					}
					wantCodeText := fmt.Sprintf("HTTP %d", code)
					if !strings.Contains(err.Error(), wantCodeText) {
						t.Fatalf("error message should include %q, got=%q", wantCodeText, err.Error())
					}
					for _, secret := range []string{upstreamLeak, apiKey, srv.URL} {
						if strings.Contains(err.Error(), secret) {
							t.Fatalf("error message leaked sensitive data %q: %q", secret, err.Error())
						}
					}
				})
			}

			t.Run("network_error_wraps_original_err", func(t *testing.T) {
				cli := newClient("http://" + internalHost + ":8096")
				sentinelNetErr := errors.New("dial tcp timeout")
				cli.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, sentinelNetErr
				})

				err := cli.SetLibraryPrimaryImage(context.Background(), "lib-1", testSamplePNG, "image/png")
				if err == nil {
					t.Fatal("expected network error, got nil")
				}
				if !errors.Is(err, sentinelNetErr) {
					t.Fatalf("expected wrapped original error %v, got %v", sentinelNetErr, err)
				}
				var statusErr *UpstreamStatusError
				if errors.As(err, &statusErr) {
					t.Fatalf("network error should not be *UpstreamStatusError: %v", err)
				}
			})

			t.Run("local_over_20MiB_returns_ErrImageTooLarge_without_upstream_call", func(t *testing.T) {
				before := uploadCalls.Load()
				cli := newClient(srv.URL)
				oversized := make([]byte, int(MaxLibraryPrimaryImageBytes)+1)
				copy(oversized, testSamplePNG)

				err := cli.SetLibraryPrimaryImage(context.Background(), "lib-1", oversized, "image/png")
				if !errors.Is(err, ErrImageTooLarge) {
					t.Fatalf("expected ErrImageTooLarge for >20MiB, got=%v", err)
				}
				if uploadCalls.Load() != before {
					t.Fatalf("oversized upload should not call upstream: before=%d after=%d", before, uploadCalls.Load())
				}
			})
		})
	}
}
