package pluginsdk

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func boolPtrForTest(v bool) *bool { return &v }

func TestIssue539_NetFetchFeaturesAndRequestContract(t *testing.T) {
	t.Run("feature_constants_and_matching", func(t *testing.T) {
		if HostFeatureNetFetchPut != "net.fetch.put.v1" {
			t.Fatalf("HostFeatureNetFetchPut = %q, want %q", HostFeatureNetFetchPut, "net.fetch.put.v1")
		}
		if HostFeatureNetFetchNoRedirect != "net.fetch.no_redirect.v1" {
			t.Fatalf("HostFeatureNetFetchNoRedirect = %q, want %q", HostFeatureNetFetchNoRedirect, "net.fetch.no_redirect.v1")
		}
		if HostFeatureNetFetchResponseHeaders != "net.fetch.response_headers.v1" {
			t.Fatalf("HostFeatureNetFetchResponseHeaders = %q, want %q", HostFeatureNetFetchResponseHeaders, "net.fetch.response_headers.v1")
		}

		features := []string{
			HostFeatureNetFetch,
			HostFeatureNetFetchPut,
			HostFeatureNetFetchNoRedirect,
			HostFeatureNetFetchResponseHeaders,
		}
		initReq := InitRequest{HostFeatures: features}
		capsResp := &HostCapabilitiesResponse{Features: features}

		for _, feat := range []string{
			HostFeatureNetFetchPut,
			HostFeatureNetFetchNoRedirect,
			HostFeatureNetFetchResponseHeaders,
			strings.ToUpper(HostFeatureNetFetchPut),
			strings.ToUpper(HostFeatureNetFetchNoRedirect),
			strings.ToUpper(HostFeatureNetFetchResponseHeaders),
		} {
			if !initReq.HasHostFeature(feat) {
				t.Fatalf("InitRequest.HasHostFeature(%q) = false, want true", feat)
			}
			if !capsResp.HasFeature(feat) {
				t.Fatalf("HostCapabilitiesResponse.HasFeature(%q) = false, want true", feat)
			}
		}
	})

	t.Run("should_follow_redirects_and_json_omitempty", func(t *testing.T) {
		reqDefault := NetFetchRequest{Method: http.MethodPut, URL: "https://example.invalid/item"}
		if !reqDefault.ShouldFollowRedirects() {
			t.Fatal("nil FollowRedirects should default to true")
		}
		rawDefault, err := json.Marshal(reqDefault)
		if err != nil {
			t.Fatalf("marshal default request failed: %v", err)
		}
		if strings.Contains(string(rawDefault), "follow_redirects") {
			t.Fatalf("nil FollowRedirects must be omitted from JSON for backwards compatibility, got %s", string(rawDefault))
		}

		reqTrue := NetFetchRequest{URL: "https://example.invalid/item", FollowRedirects: boolPtrForTest(true)}
		if !reqTrue.ShouldFollowRedirects() {
			t.Fatal("FollowRedirects=true should return true")
		}
		rawTrue, err := json.Marshal(reqTrue)
		if err != nil {
			t.Fatalf("marshal true request failed: %v", err)
		}
		if !strings.Contains(string(rawTrue), `"follow_redirects":true`) {
			t.Fatalf("expected follow_redirects:true in JSON, got %s", string(rawTrue))
		}

		reqFalse := NetFetchRequest{URL: "https://example.invalid/item", FollowRedirects: boolPtrForTest(false)}
		if reqFalse.ShouldFollowRedirects() {
			t.Fatal("FollowRedirects=false should return false")
		}
		rawFalse, err := json.Marshal(reqFalse)
		if err != nil {
			t.Fatalf("marshal false request failed: %v", err)
		}
		if !strings.Contains(string(rawFalse), `"follow_redirects":false`) {
			t.Fatalf("expected follow_redirects:false in JSON, got %s", string(rawFalse))
		}
	})

	t.Run("hostclient_roundtrip_put_no_redirect_and_diagnostic_headers", func(t *testing.T) {
		var gotReq NetFetchRequest
		sockPath, cleanup := startMockHostUDS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/host/v1/net/fetch" {
				http.NotFound(w, r)
				return
			}
			if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
				t.Errorf("decode NetFetchRequest failed: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(NetFetchResponse{
				StatusCode:  http.StatusFound,
				ContentType: "application/json",
				Headers: map[string]string{
					"Content-Type":  "application/json",
					"ETag":          `"v1"`,
					"Last-Modified": "Mon, 28 Dec 2026 00:00:00 GMT",
					"Retry-After":   "15",
					"X-Request-Id":  "req-sdk-123",
					"X-Trace-Id":    "trace-sdk-456",
					"CF-Ray":        "9000abc-SJC",
				},
				Body: `{"redirected":false}`,
			})
		}))
		defer cleanup()

		cli := NewHostClient(sockPath, "mock-sdk-token")
		resp, err := cli.NetFetch(context.Background(), NetFetchRequest{
			Method:          http.MethodPut,
			URL:             "https://example.invalid/v1/snapshot",
			Headers:         map[string]string{"Content-Type": "application/json", "X-Idempotency-Key": "k-1"},
			Body:            `{"status":"ok"}`,
			FollowRedirects: boolPtrForTest(false),
		})
		if err != nil {
			t.Fatalf("HostClient.NetFetch failed: %v", err)
		}
		if gotReq.Method != http.MethodPut || gotReq.Body != `{"status":"ok"}` {
			t.Fatalf("unexpected forwarded request: %+v", gotReq)
		}
		if gotReq.FollowRedirects == nil || *gotReq.FollowRedirects {
			t.Fatalf("expected FollowRedirects=false forwarded, got %+v", gotReq.FollowRedirects)
		}
		if resp.StatusCode != http.StatusFound || resp.Body != `{"redirected":false}` {
			t.Fatalf("unexpected NetFetchResponse: %+v", resp)
		}
		for k, want := range map[string]string{
			"X-Request-Id": "req-sdk-123",
			"X-Trace-Id":   "trace-sdk-456",
			"CF-Ray":       "9000abc-SJC",
		} {
			if got := resp.Headers[k]; got != want {
				t.Fatalf("resp.Headers[%q] = %q, want %q", k, got, want)
			}
		}
	})
}
