package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

func loginForTestToken(t *testing.T, baseURL, username, password string) string {
	t.Helper()
	form := url.Values{}
	form.Set("username", username)
	form.Set("password", password)
	resp, err := http.Post(baseURL+"/api/v1/login/access-token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("登录请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("登录状态码异常: %d", resp.StatusCode)
	}
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.AccessToken == "" {
		t.Fatalf("解析登录令牌失败: %v", err)
	}
	return body.AccessToken
}

func TestIssue474_PluginDashboardWidgetsAPIRouteAuthAndEmptyResponse(t *testing.T) {
	srv, _, database, cleanup := newTestServer(t)
	defer cleanup()

	// 创建普通非超管用户用于权限隔离验证
	ctx := context.Background()
	hashedPwd, err := auth.HashPassword("Member@2026!")
	if err != nil {
		t.Fatalf("生成密码哈希失败: %v", err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "normalmember",
		HashedPassword: hashedPwd,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatalf("创建普通用户失败: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. 未认证返回 401
	unauthResp, err := http.Get(ts.URL + "/api/v1/plugin/dashboard/widgets")
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未认证访问 /api/v1/plugin/dashboard/widgets 应返回 401，实际=%d", unauthResp.StatusCode)
	}

	// 2. 普通成员返回 403（与仪表盘/插件动作权限一致）
	memberToken := loginForTestToken(t, ts.URL, "normalmember", "Member@2026!")
	memberReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/plugin/dashboard/widgets", nil)
	memberReq.Header.Set("Authorization", "Bearer "+memberToken)
	memberResp, err := http.DefaultClient.Do(memberReq)
	if err != nil {
		t.Fatal(err)
	}
	memberResp.Body.Close()
	if memberResp.StatusCode != http.StatusForbidden {
		t.Fatalf("普通成员访问 /api/v1/plugin/dashboard/widgets 应返回 403，实际=%d", memberResp.StatusCode)
	}

	// 3. 管理员登录访问（PluginManager 为 nil 时优雅返回 200 空数组 []，且不落入 /plugin/{id} 404）
	adminToken := loginForTestToken(t, ts.URL, "admin", "Admin@2026!")
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/plugin/dashboard/widgets", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("管理员访问 /api/v1/plugin/dashboard/widgets 应返回 200，实际=%d", resp.StatusCode)
	}
	var items []pluginhost.DashboardWidgetEntry
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		t.Fatalf("解码响应失败: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("未安装插件时应返回空数组，实际=%+v", items)
	}
}
