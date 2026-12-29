package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestIssue531_SiteUserDataPermissionAndFeatureConstants(t *testing.T) {
	if PermSiteUserDataRead != "site:userdata:read" {
		t.Fatalf("PermSiteUserDataRead 常量值异常: got=%q want=%q", PermSiteUserDataRead, "site:userdata:read")
	}
	if HostFeatureSiteUserData != "site.userdata.v1" {
		t.Fatalf("HostFeatureSiteUserData 常量值异常: got=%q want=%q", HostFeatureSiteUserData, "site.userdata.v1")
	}
	if !IsValidPermission(PermSiteUserDataRead) {
		t.Fatalf("IsValidPermission(%q) 应返回 true", PermSiteUserDataRead)
	}

	info := DescribePermission(PermSiteUserDataRead)
	if info.Permission != PermSiteUserDataRead || info.RiskLevel != RiskLevelLow || info.HighRisk {
		t.Fatalf("site:userdata:read 风险属性异常: %+v", info)
	}
	if strings.TrimSpace(info.Label) == "" || !strings.Contains(info.Description, PermSiteRead) {
		t.Fatalf("site:userdata:read 中文文案应说明独立于 site:read: %+v", info)
	}

	found := false
	for _, item := range PermissionRiskCatalog() {
		if item.Permission == PermSiteUserDataRead {
			found = true
			if item != info {
				t.Fatalf("PermissionRiskCatalog 与 DescribePermission 不一致: catalog=%+v describe=%+v", item, info)
			}
			break
		}
	}
	if !found {
		t.Fatal("PermissionRiskCatalog 缺少 site:userdata:read")
	}

	manifestYAML := `api_version: 1
runtime: binary
id: SiteStatsDemo
name: SiteStatsDemo
version: 1.0.0
binary: bin/sitestats
permissions:
  - site:userdata:read
`
	m, err := ParseManifest([]byte(manifestYAML))
	if err != nil {
		t.Fatalf("ParseManifest 应接受 site:userdata:read 权限: %v", err)
	}
	if !m.HasPermission(PermSiteUserDataRead) {
		t.Fatalf("manifest.HasPermission(site:userdata:read) 应返回 true")
	}
	if m.HasPermission(PermSiteRead) {
		t.Fatalf("仅声明 site:userdata:read 不应隐式包含 site:read")
	}
}

func TestIssue531_HostClientListSiteUserData(t *testing.T) {
	ctx := context.Background()

	t.Run("success_with_items", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/sites/user-data", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Errorf("expected GET, got %s", r.Method)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(SiteUserDataResponse{
				Ready: true,
				Items: []SiteUserDataItem{
					{
						SiteID:        1,
						Name:          "SiteA",
						Domain:        "site-a.example.test",
						SiteUserID:    "10001",
						Username:      "alice",
						UserLevel:     "Power User",
						JoinAt:        "2024-01-15",
						Bonus:         12345.5,
						Upload:        1099511627776,
						Download:      549755813888,
						Ratio:         2.0,
						Seeding:       42,
						SeedingSize:   2199023255552,
						Leeching:      1,
						LeechingSize:  1073741824,
						MessageUnread: 2,
						UpdatedDay:    "2026-12-29",
						UpdatedTime:   "18:30:00",
						UpdatedAt:     "2026-12-29 18:30:00",
					},
				},
			})
		})
		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		cli := NewHostClient(sock, "test-token")
		resp, err := cli.ListSiteUserData(ctx)
		if err != nil {
			t.Fatalf("ListSiteUserData failed: %v", err)
		}
		if !resp.Ready || len(resp.Items) != 1 {
			t.Fatalf("unexpected response: %+v", resp)
		}
		it := resp.Items[0]
		if it.SiteID != 1 || it.Domain != "site-a.example.test" || it.SiteUserID != "10001" ||
			it.Username != "alice" || it.Upload != 1099511627776 || it.Seeding != 42 || it.MessageUnread != 2 {
			t.Fatalf("item fields mismatch: %+v", it)
		}
	})

	t.Run("empty_not_ready_and_non_nil_items", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/sites/user-data", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// 即使旧响应返回 items: null，SDK 也应归一为非 nil 空切片
			_, _ = w.Write([]byte(`{"ready":false,"items":null}`))
		})
		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		cli := NewHostClient(sock, "test-token")
		resp, err := cli.ListSiteUserData(ctx)
		if err != nil {
			t.Fatalf("ListSiteUserData empty failed: %v", err)
		}
		if resp.Ready {
			t.Fatalf("expected ready=false, got true")
		}
		if resp.Items == nil || len(resp.Items) != 0 {
			t.Fatalf("expected non-nil empty slice, got %#v", resp.Items)
		}
	})

	t.Run("forbidden_403_not_unsupported", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/sites/user-data", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(HeaderHostRejectReason, HostRejectReasonAuth)
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "缺少权限: site:userdata:read"})
		})
		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		cli := NewHostClient(sock, "test-token")
		_, err := cli.ListSiteUserData(ctx)
		if !errors.Is(err, ErrForbidden) || !IsHostStatus(err, http.StatusForbidden) {
			t.Fatalf("expected ErrForbidden + 403, got: %v", err)
		}
		if IsUnsupportedCapability(err) {
			t.Fatalf("403 must not be classified as ErrUnsupportedCapability: %v", err)
		}
	})

	t.Run("unsupported_404_405_501", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			code int
			body string
		}{
			{name: "404_plain", code: http.StatusNotFound, body: "404 page not found\n"},
			{name: "404_json", code: http.StatusNotFound, body: `{"success":false,"message":"not found"}`},
			{name: "405_method_not_allowed", code: http.StatusMethodNotAllowed, body: `{"success":false,"message":"method not allowed"}`},
			{name: "501_not_implemented", code: http.StatusNotImplemented, body: `{"success":false,"message":"not implemented"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mux := http.NewServeMux()
				mux.HandleFunc("/host/v1/sites/user-data", func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.code)
					_, _ = w.Write([]byte(tc.body))
				})
				sock, cleanup := startMockHostUDS(t, mux)
				defer cleanup()

				cli := NewHostClient(sock, "test-token")
				_, err := cli.ListSiteUserData(ctx)
				if !errors.Is(err, ErrUnsupportedCapability) || !IsUnsupportedCapability(err) {
					t.Fatalf("%s expected ErrUnsupportedCapability, got: %v", tc.name, err)
				}
				if !IsHostStatus(err, tc.code) {
					t.Fatalf("%s expected IsHostStatus(%d)=true, got err: %v", tc.name, tc.code, err)
				}
			})
		}
	})
}
