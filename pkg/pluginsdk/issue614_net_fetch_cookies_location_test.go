package pluginsdk

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestIssue614_NetFetchCookiesAndLocationSDKContract(t *testing.T) {
	t.Run("feature_constants_and_matching", func(t *testing.T) {
		if HostFeatureNetFetchCookies != "net.fetch.cookies.v1" {
			t.Fatalf("HostFeatureNetFetchCookies = %q, want %q", HostFeatureNetFetchCookies, "net.fetch.cookies.v1")
		}
		if HostFeatureNetFetchRedirectLocation != "net.fetch.redirect_location.v1" {
			t.Fatalf("HostFeatureNetFetchRedirectLocation = %q, want %q", HostFeatureNetFetchRedirectLocation, "net.fetch.redirect_location.v1")
		}

		features := []string{
			HostFeatureNetFetch,
			HostFeatureNetFetchNoRedirect,
			HostFeatureNetFetchCookies,
			HostFeatureNetFetchRedirectLocation,
		}
		initReq := InitRequest{HostFeatures: features}
		capsResp := &HostCapabilitiesResponse{Features: features}

		for _, feat := range []string{
			HostFeatureNetFetchCookies,
			HostFeatureNetFetchRedirectLocation,
			strings.ToUpper(HostFeatureNetFetchCookies),
			strings.ToUpper(HostFeatureNetFetchRedirectLocation),
		} {
			if !initReq.HasHostFeature(feat) {
				t.Fatalf("InitRequest.HasHostFeature(%q) = false, want true", feat)
			}
			if !capsResp.HasFeature(feat) {
				t.Fatalf("HostCapabilitiesResponse.HasFeature(%q) = false, want true", feat)
			}
		}
	})

	t.Run("json_omitempty_backwards_compatibility", func(t *testing.T) {
		reqDefault := NetFetchRequest{Method: http.MethodGet, URL: "https://example.com/check"}
		rawReq, err := json.Marshal(reqDefault)
		if err != nil {
			t.Fatalf("marshal default NetFetchRequest failed: %v", err)
		}
		if strings.Contains(string(rawReq), "include_response_cookies") {
			t.Fatalf("default IncludeResponseCookies=false must be omitted from JSON, got %s", string(rawReq))
		}

		reqOptIn := NetFetchRequest{
			Method:                 http.MethodGet,
			URL:                    "https://example.com/check",
			FollowRedirects:        boolPtrForTest(false),
			IncludeResponseCookies: true,
		}
		rawOptIn, err := json.Marshal(reqOptIn)
		if err != nil {
			t.Fatalf("marshal opt-in NetFetchRequest failed: %v", err)
		}
		if !strings.Contains(string(rawOptIn), `"include_response_cookies":true`) {
			t.Fatalf("expected include_response_cookies:true in JSON, got %s", string(rawOptIn))
		}

		respEmpty := NetFetchResponse{StatusCode: http.StatusOK, Body: "ok"}
		rawResp, err := json.Marshal(respEmpty)
		if err != nil {
			t.Fatalf("marshal empty NetFetchResponse failed: %v", err)
		}
		if strings.Contains(string(rawResp), "set_cookies") || strings.Contains(string(rawResp), "location") {
			t.Fatalf("empty SetCookies/Location must be omitted from JSON, got %s", string(rawResp))
		}
	})

	t.Run("hostclient_roundtrip_cookies_and_location", func(t *testing.T) {
		wantCookies := []string{
			"session_id=demo_val_1; Expires=Wed, 21 Oct 2026 07:28:00 GMT; Path=/; HttpOnly; Secure",
			"cf_clearance=demo_val_2; Expires=Thu, 22 Oct 2026 07:28:00 GMT; Path=/; SameSite=Lax",
		}
		const wantLocation = "https://example.com/dashboard?step=2"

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
				ContentType: "text/plain",
				Headers:     map[string]string{"Content-Type": "text/plain", "X-Request-Id": "req-614"},
				SetCookies:  wantCookies,
				Location:    wantLocation,
				Body:        "redirect",
			})
		}))
		defer cleanup()

		cli := NewHostClient(sockPath, "mock-sdk-token")
		resp, err := cli.NetFetch(context.Background(), NetFetchRequest{
			Method:                 http.MethodGet,
			URL:                    "https://example.com/start",
			FollowRedirects:        boolPtrForTest(false),
			IncludeResponseCookies: true,
		})
		if err != nil {
			t.Fatalf("HostClient.NetFetch failed: %v", err)
		}
		if !gotReq.IncludeResponseCookies {
			t.Fatalf("expected IncludeResponseCookies=true forwarded, got %+v", gotReq)
		}
		if gotReq.FollowRedirects == nil || *gotReq.FollowRedirects {
			t.Fatalf("expected FollowRedirects=false forwarded, got %+v", gotReq.FollowRedirects)
		}
		if !slices.Equal(resp.SetCookies, wantCookies) {
			t.Fatalf("resp.SetCookies = %#v, want %#v", resp.SetCookies, wantCookies)
		}
		if resp.Location != wantLocation {
			t.Fatalf("resp.Location = %q, want %q", resp.Location, wantLocation)
		}
		if _, exists := resp.Headers["Set-Cookie"]; exists {
			t.Fatalf("Set-Cookie must not appear in Headers: %+v", resp.Headers)
		}
		if _, exists := resp.Headers["Location"]; exists {
			t.Fatalf("Location must not appear in Headers: %+v", resp.Headers)
		}
	})
}
