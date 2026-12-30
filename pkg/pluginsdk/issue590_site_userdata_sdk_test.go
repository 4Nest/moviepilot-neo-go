package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestIssue590_PermissionsEventsAndFeatureConstants(t *testing.T) {
	if PermSiteUserDataRefresh != "site:userdata:refresh" {
		t.Fatalf("PermSiteUserDataRefresh = %q", PermSiteUserDataRefresh)
	}
	if !IsValidPermission(PermSiteUserDataRefresh) {
		t.Fatal("IsValidPermission(site:userdata:refresh) should be true")
	}
	info := DescribePermission(PermSiteUserDataRefresh)
	if info.RiskLevel != RiskLevelHigh || !info.HighRisk {
		t.Fatalf("site:userdata:refresh must be high risk: %+v", info)
	}
	if !IsKnownPluginEvent(EventSiteUserDataRefreshed) {
		t.Fatal("site.userdata.refreshed must be in knownPluginEvents")
	}
	if HostFeatureSiteSummaryURL != "site.summary_url.v1" ||
		HostFeatureSiteUserDataStatus != "site.userdata_status.v1" ||
		HostFeatureSiteUserDataRefresh != "site.userdata_refresh.v1" {
		t.Fatalf("unexpected feature constants: %q %q %q", HostFeatureSiteSummaryURL, HostFeatureSiteUserDataStatus, HostFeatureSiteUserDataRefresh)
	}

	m, err := ParseManifest([]byte(`api_version: 1
runtime: binary
id: SiteRefreshDemo
name: SiteRefreshDemo
version: 1.0.0
binary: bin/demo
permissions:
  - site:userdata:read
  - site:userdata:refresh
events:
  - site.userdata.refreshed
`))
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	if !m.HasPermission(PermSiteUserDataRefresh) || !m.SubscribesEvent(EventSiteUserDataRefreshed) {
		t.Fatalf("manifest permission/event parsing mismatch: %+v", m)
	}
}

func TestIssue590_ClassifySiteUserDataErrorCodeAndSanitization(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"站点鉴权失效（HTTP 401） cookie=mock-secret-cookie", SiteUserDataErrorAuthFailed},
		{"站点返回登录页，Cookie 可能已失效 https://priv.example.test/?passkey=mock-passkey", SiteUserDataErrorAuthFailed},
		{"站点触发人机验证/Cloudflare 质询页（HTTP 403）", SiteUserDataErrorRateLimited},
		{"HTTP 429 too many requests from tracker.example.test", SiteUserDataErrorRateLimited},
		{"context deadline exceeded while connecting to tracker.example.test", SiteUserDataErrorTimeout},
		{"dial tcp: lookup tracker.example.test: no such host", SiteUserDataErrorNetworkError},
		{"站点返回异常页面，未提取到有效用户信息", SiteUserDataErrorParseError},
		{"站点已停用 disabled", SiteUserDataErrorSiteDisabled},
		{"公开站点不支持个人做种数据", SiteUserDataErrorUnsupported},
		{"some unexpected failure with token=mock-token-value", SiteUserDataErrorUnknown},
	}

	for _, tc := range cases {
		got := ClassifySiteUserDataErrorCode(tc.raw)
		if got != tc.want {
			t.Fatalf("ClassifySiteUserDataErrorCode(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if !IsKnownSiteUserDataErrorCode(got) {
			t.Fatalf("result %q is not in known error code whitelist", got)
		}
		for _, leak := range []string{"mock-secret", "mock-passkey", "mock-token", "example.test"} {
			if strings.Contains(got, leak) {
				t.Fatalf("classified error code leaked %q: %q", leak, got)
			}
		}
	}
}

func TestIssue590_SiteUserDataItem_SeedingSizeKnownMarshalJSON(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }

	// 1. SeedingSizeKnown = false 时省略 seeding_size 键，避免伪造 0
	unknownItem := SiteUserDataItem{
		SiteID:           1,
		Name:             "SiteUnknown",
		Domain:           "unknown.example.test",
		Seeding:          12,
		SeedingSize:      0,
		SeedingSizeKnown: boolPtr(false),
		LastRefreshOK:    boolPtr(true),
		LastRefreshAt:    "2026-12-30 10:00:00",
	}
	rawUnknown, err := json.Marshal(unknownItem)
	if err != nil {
		t.Fatalf("marshal unknown item failed: %v", err)
	}
	var mUnknown map[string]any
	if err := json.Unmarshal(rawUnknown, &mUnknown); err != nil {
		t.Fatalf("unmarshal unknown item failed: %v", err)
	}
	if _, hasKey := mUnknown["seeding_size"]; hasKey {
		t.Fatalf("seeding_size_known=false must omit seeding_size key: %s", string(rawUnknown))
	}
	if mUnknown["seeding_size_known"] != false {
		t.Fatalf("expected seeding_size_known=false, got: %s", string(rawUnknown))
	}

	// 2. SeedingSizeKnown = true 且 0 做种时保留 "seeding_size":0 与 "seeding_size_known":true
	zeroItem := SiteUserDataItem{
		SiteID:           2,
		Name:             "SiteZero",
		Domain:           "zero.example.test",
		Seeding:          0,
		SeedingSize:      0,
		SeedingSizeKnown: boolPtr(true),
	}
	rawZero, err := json.Marshal(zeroItem)
	if err != nil {
		t.Fatalf("marshal zero item failed: %v", err)
	}
	var mZero map[string]any
	if err := json.Unmarshal(rawZero, &mZero); err != nil {
		t.Fatalf("unmarshal zero item failed: %v", err)
	}
	if mZero["seeding_size"] != float64(0) || mZero["seeding_size_known"] != true {
		t.Fatalf("expected seeding_size=0 and seeding_size_known=true, got: %s", string(rawZero))
	}
}

func TestIssue590_HostClientRefreshSiteUserData(t *testing.T) {
	ctx := context.Background()

	t.Run("success", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/sites/user-data/refresh", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("expected POST, got %s", r.Method)
			}
			var req SiteUserDataRefreshRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(SiteUserDataRefreshResponse{
				Scope:          "sites",
				RequestedCount: len(req.SiteIDs),
				SucceededCount: 1,
				FailedCount:    1,
				RefreshedAt:    "2026-12-30T08:00:00Z",
				Results: []SiteUserDataRefreshSiteResult{
					{SiteID: 1, OK: true},
					{SiteID: 2, OK: false, ErrorCode: SiteUserDataErrorTimeout},
				},
			})
		})
		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		resp, err := NewHostClient(sock, "tok").RefreshSiteUserData(ctx, SiteUserDataRefreshRequest{SiteIDs: []int64{1, 2}})
		if err != nil {
			t.Fatalf("RefreshSiteUserData failed: %v", err)
		}
		if resp.Scope != "sites" || resp.SucceededCount != 1 || resp.FailedCount != 1 || len(resp.Results) != 2 {
			t.Fatalf("unexpected refresh response: %+v", resp)
		}
	})

	t.Run("rate_limited_429", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/sites/user-data/refresh", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"success":false,"code":"rate_limited","message":"冷却中","retry_after":45}`))
		})
		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		_, err := NewHostClient(sock, "tok").RefreshSiteUserData(ctx, SiteUserDataRefreshRequest{})
		if !IsRateLimited(err) || RateLimitRetryAfter(err) != 45*time.Second {
			t.Fatalf("expected 429 HostRateLimitError with 45s retry_after, got: %v", err)
		}
	})

	t.Run("forbidden_403_and_unsupported_404", func(t *testing.T) {
		mux403 := http.NewServeMux()
		mux403.HandleFunc("/host/v1/sites/user-data/refresh", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(HeaderHostRejectReason, HostRejectReasonAuth)
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "缺少权限: site:userdata:refresh"})
		})
		sock403, cleanup403 := startMockHostUDS(t, mux403)
		defer cleanup403()
		_, err := NewHostClient(sock403, "tok").RefreshSiteUserData(ctx, SiteUserDataRefreshRequest{})
		if !errors.Is(err, ErrForbidden) || IsUnsupportedCapability(err) {
			t.Fatalf("403 expected ErrForbidden (not unsupported), got: %v", err)
		}

		mux404 := http.NewServeMux()
		sock404, cleanup404 := startMockHostUDS(t, mux404)
		defer cleanup404()
		_, err = NewHostClient(sock404, "tok").RefreshSiteUserData(ctx, SiteUserDataRefreshRequest{})
		if !errors.Is(err, ErrUnsupportedCapability) {
			t.Fatalf("404 expected ErrUnsupportedCapability, got: %v", err)
		}
	})
}
