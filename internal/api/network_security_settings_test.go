package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/netguard"
)

func TestSystemEnv_NetworkAndSSRFRangesHotReloadAndValidation(t *testing.T) {
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")
	t.Setenv("NO_PROXY", "")

	fx := newBatch4DTestFixture(t, false)
	ctx := context.Background()

	// 1. GET /api/v1/system/env 应默认包含网络代理与 SSRF 白名单键
	rrGet := fx.doJSON(t, http.MethodGet, "/api/v1/system/env", nil)
	if rrGet.Code != http.StatusOK {
		t.Fatalf("GET /system/env failed: %d %s", rrGet.Code, rrGet.Body.String())
	}
	var envResp struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rrGet.Body.Bytes(), &envResp); err != nil {
		t.Fatalf("decode env resp: %v", err)
	}
	for _, k := range []string{"PROXY_HOST", "NO_PROXY", "GITHUB_PROXY", "IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "SECURITY_IMAGE_DOMAINS"} {
		if _, ok := envResp.Data[k]; !ok {
			t.Fatalf("GET /system/env 缺少键 %q", k)
		}
	}

	// 2. 非法 CIDR 与全通网段必须返回 400 拒绝落库
	for _, bad := range []any{
		[]string{"0.0.0.0/0"},
		[]string{"::/0"},
		[]string{"not-a-cidr"},
		"198.18.0.0/99",
	} {
		rrBad := fx.doJSON(t, http.MethodPost, "/api/v1/system/env", map[string]any{
			"IMAGE_PROXY_ALLOWED_PRIVATE_RANGES": bad,
		})
		if rrBad.Code != http.StatusBadRequest {
			t.Fatalf("非法网段 %v 期望 HTTP 400，实际=%d body=%s", bad, rrBad.Code, rrBad.Body.String())
		}
	}

	// 3. 默认状态下 CGNAT (100.64.1.16) 与 IPv6 FakeIP ULA (fc00::16) 属于受限地址；通过 /system/env 保存后立即热生效放行
	if !domain.IsBlockedExternalIP(ctx, net.ParseIP("100.64.1.16")) {
		t.Fatalf("保存前 100.64.1.16 应默认受限")
	}
	if !domain.IsBlockedExternalIP(ctx, net.ParseIP("fc00::16")) {
		t.Fatalf("保存前 fc00::16 应默认受限")
	}

	rrSet := fx.doJSON(t, http.MethodPost, "/api/v1/system/env", map[string]any{
		"IMAGE_PROXY_ALLOWED_PRIVATE_RANGES": []string{"100.64.0.0/10", "fc00::/18"},
		"NO_PROXY":                           "localhost, 192.168.0.0/16, .local",
	})
	if rrSet.Code != http.StatusOK {
		t.Fatalf("保存合法网络与 SSRF 白名单失败: %d %s", rrSet.Code, rrSet.Body.String())
	}

	if domain.IsBlockedExternalIP(ctx, net.ParseIP("100.64.1.16")) {
		t.Fatalf("保存 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES 后 100.64.1.16 应立即热生效放行")
	}
	if domain.IsBlockedExternalIP(ctx, net.ParseIP("fc00::16")) {
		t.Fatalf("保存 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES 后 fc00::16 应立即热生效放行")
	}
	if !domain.IsBlockedExternalIP(ctx, net.ParseIP("::1")) {
		t.Fatalf("未加入白名单的 ::1 必须保持严格拦截")
	}
	if gotNP := netguard.RuntimeNoProxy(ctx); gotNP != "localhost,192.168.0.0/16,.local" {
		t.Fatalf("运行期 NO_PROXY 热生效结果异常: got=%q", gotNP)
	}
}
