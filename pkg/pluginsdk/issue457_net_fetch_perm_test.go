package pluginsdk

import (
	"strings"
	"testing"
)

func TestIssue457NetFetchPermissionSpecAndIsolation(t *testing.T) {
	if PermNetFetch != "net:fetch" {
		t.Fatalf("PermNetFetch 常量值异常: got=%q want=%q", PermNetFetch, "net:fetch")
	}
	if !IsValidPermission(PermNetFetch) {
		t.Fatalf("PermNetFetch (%q) 必须是合法权限", PermNetFetch)
	}

	netInfo := DescribePermission(PermNetFetch)
	if netInfo.Permission != PermNetFetch {
		t.Fatalf("DescribePermission(PermNetFetch).Permission = %q, want %q", netInfo.Permission, PermNetFetch)
	}
	if netInfo.RiskLevel != RiskLevelMedium {
		t.Fatalf("net:fetch 风险等级应为 %q，实际=%q", RiskLevelMedium, netInfo.RiskLevel)
	}
	if netInfo.HighRisk {
		t.Fatalf("net:fetch 不应标记为 HighRisk（受宿主 SSRF 保护且不携带站点 Cookie）: %+v", netInfo)
	}
	if netInfo.Label != "外发公网 HTTP 请求" {
		t.Fatalf("net:fetch Label 异常: got=%q", netInfo.Label)
	}
	for _, kw := range []string{"SSRF", "公网", "Cookie"} {
		if !strings.Contains(netInfo.Description, kw) {
			t.Fatalf("net:fetch Description 应准确说明能力与边界（缺少 %q）: %q", kw, netInfo.Description)
		}
	}

	// 验证 PermissionRiskCatalog 已收录 net:fetch 且与 DescribePermission 一致
	catalog := PermissionRiskCatalog()
	foundNet := false
	foundMeta := false
	for _, item := range catalog {
		switch item.Permission {
		case PermNetFetch:
			foundNet = true
			if item != netInfo {
				t.Fatalf("PermissionRiskCatalog 中的 net:fetch 与 DescribePermission 不一致: catalog=%+v describe=%+v", item, netInfo)
			}
		case PermMetadataRead:
			foundMeta = true
			if item.RiskLevel != RiskLevelLow || item.HighRisk {
				t.Fatalf("metadata:read 应保持 low 风险: %+v", item)
			}
			if strings.Contains(item.Description, "net/fetch") || strings.Contains(item.Description, "net:fetch") {
				t.Fatalf("metadata:read 描述不应暗含 net/fetch 外发能力: %q", item.Description)
			}
		}
	}
	if !foundNet {
		t.Fatal("PermissionRiskCatalog 缺少 net:fetch")
	}
	if !foundMeta {
		t.Fatal("PermissionRiskCatalog 缺少 metadata:read")
	}

	// 校验 metadata:read 与 net:fetch 在 manifest 权限声明上严格隔离
	metaOnly := Manifest{
		APIVersion:  CurrentAPIVersion,
		Runtime:     RuntimeBinary,
		ID:          "MetaOnlyDemo",
		Version:     "1.0.0",
		Binary:      "bin/meta-only",
		Permissions: []string{PermMetadataRead},
	}
	metaOnly.Normalize()
	if err := metaOnly.Validate(); err != nil {
		t.Fatalf("仅声明 metadata:read 的 manifest 校验失败: %v", err)
	}
	if metaOnly.HasPermission(PermNetFetch) {
		t.Fatal("metadata:read 严禁隐式包含 net:fetch")
	}

	netOnly := Manifest{
		APIVersion:  CurrentAPIVersion,
		Runtime:     RuntimeBinary,
		ID:          "NetOnlyDemo",
		Version:     "1.0.0",
		Binary:      "bin/net-only",
		Permissions: []string{PermNetFetch},
	}
	netOnly.Normalize()
	if err := netOnly.Validate(); err != nil {
		t.Fatalf("仅声明 net:fetch 的 manifest 校验失败: %v", err)
	}
	if !netOnly.HasPermission(PermNetFetch) {
		t.Fatal("声明 net:fetch 的 manifest 应满足 HasPermission(PermNetFetch)")
	}
	if netOnly.HasPermission(PermMetadataRead) {
		t.Fatal("net:fetch 严禁隐式包含 metadata:read")
	}
}
