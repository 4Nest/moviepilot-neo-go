package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIssue649_NetFetchErrorMappingDistinct502And403Policy(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/net/fetch", func(w http.ResponseWriter, r *http.Request) {
		var req NetFetchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.URL {
		case "https://missing.example.invalid/hook":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(APIResponse{
				Success: false,
				Message: "解析外网目标域名失败: missing.example.invalid",
			})
		case "http://127.0.0.1/admin":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(HeaderHostRejectReason, HostRejectReasonPolicy)
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(APIResponse{
				Success: false,
				Message: "目标地址被 SSRF 安全策略拦截: 目标地址 127.0.0.1 属于本机回环网段",
			})
		case "https://example.com/no-perm":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(APIResponse{
				Success: false,
				Message: "插件未获授权权限 net:fetch",
			})
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(NetFetchResponse{StatusCode: http.StatusOK, Body: "ok"})
		}
	})

	sockDir, err := os.MkdirTemp("", "mp-sdk-649-*")
	if err != nil {
		t.Fatalf("mkdirtemp failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix failed: %v", err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	cli := NewHostClient(sockPath, "tok-sdk-649")
	ctx := context.Background()

	// 1. 宿主返回 502 DNS 解析失败：绝不映射为 ErrPolicyBlocked / ErrForbidden，且保留 502 状态码与脱敏消息
	t.Run("502_dns_failure_not_mapped_to_policy_or_forbidden", func(t *testing.T) {
		resp, err := cli.NetFetch(ctx, NetFetchRequest{
			Method: http.MethodPost,
			URL:    "https://missing.example.invalid/hook",
		})
		if err == nil || resp != nil {
			t.Fatalf("期望返回 502 错误，实际 resp=%+v err=%v", resp, err)
		}
		if errors.Is(err, ErrPolicyBlocked) {
			t.Fatalf("502 DNS 失败绝不能命中 ErrPolicyBlocked，实际=%v", err)
		}
		if errors.Is(err, ErrForbidden) {
			t.Fatalf("502 DNS 失败绝不能命中 ErrForbidden，实际=%v", err)
		}
		if errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("502 DNS 失败不应命中 ErrResponseTooLarge，实际=%v", err)
		}
		if !IsHostStatus(err, http.StatusBadGateway) {
			t.Fatalf("期望 IsHostStatus(502)=true，实际=%v", err)
		}
		if !strings.Contains(err.Error(), "解析外网目标域名失败: missing.example.invalid") {
			t.Fatalf("期望保留脱敏可读的 DNS 失败信息，实际=%q", err.Error())
		}
	})

	// 2. 宿主返回 403 + X-MP-Host-Reject-Reason: policy：严格保持 ErrPolicyBlocked（同时 Unwrap 命中 ErrForbidden 与 403）
	t.Run("403_policy_maps_to_err_policy_blocked_with_unwrap", func(t *testing.T) {
		resp, err := cli.NetFetch(ctx, NetFetchRequest{
			Method: http.MethodGet,
			URL:    "http://127.0.0.1/admin",
		})
		if err == nil || resp != nil {
			t.Fatalf("期望返回 403 policy 错误，实际 resp=%+v err=%v", resp, err)
		}
		if !errors.Is(err, ErrPolicyBlocked) {
			t.Fatalf("403 policy 必须命中 ErrPolicyBlocked，实际=%v", err)
		}
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("403 policy 必须保持 Unwrap 兼容 ErrForbidden，实际=%v", err)
		}
		if !IsHostStatus(err, http.StatusForbidden) {
			t.Fatalf("403 policy 必须保留 403 状态码，实际=%v", err)
		}
	})

	// 3. 宿主返回普通 403（无 policy 头）：仅命中 ErrForbidden，不误判为 ErrPolicyBlocked
	t.Run("403_without_policy_header_maps_to_forbidden_only", func(t *testing.T) {
		_, err := cli.NetFetch(ctx, NetFetchRequest{
			Method: http.MethodGet,
			URL:    "https://example.com/no-perm",
		})
		if !errors.Is(err, ErrForbidden) || errors.Is(err, ErrPolicyBlocked) {
			t.Fatalf("普通 403 权限不足应仅命中 ErrForbidden 而非 ErrPolicyBlocked，实际=%v", err)
		}
	})
}
