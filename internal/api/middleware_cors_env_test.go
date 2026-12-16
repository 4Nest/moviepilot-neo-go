package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
)

type corsMemConfigStore struct {
	data map[string]any
}

func (s *corsMemConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	v, ok := s.data[key]
	return v, ok, nil
}
func (s *corsMemConfigStore) SetConfig(_ context.Context, key string, value any) error {
	s.data[key] = value
	return nil
}
func (s *corsMemConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	cp := make(map[string]any, len(s.data))
	for k, v := range s.data {
		cp[k] = v
	}
	return cp, nil
}

func TestCORSAllowOrigins_EnvFallback_DBOverride_Revocation_And_Boundaries(t *testing.T) {
	ctx := context.Background()
	store := &corsMemConfigStore{data: map[string]any{}}
	boot, err := config.LoadBootstrap(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfgMgr := config.NewManager(boot, store)
	srv := &Server{deps: Dependencies{Config: cfgMgr}}
	handler := srv.corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// 1. 仅设置进程环境变量时：命中白名单放行（含 JSON/分号/逗号/空格/大小写/尾斜杠/端口精准匹配）且 EnvProjection 可见
	t.Setenv("CORS_ALLOW_ORIGINS", "https://Old.Example.com:8443/; https://mobile.example.com, *")
	proj, err := cfgMgr.EnvProjection(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if proj["CORS_ALLOW_ORIGINS"] != "https://Old.Example.com:8443/; https://mobile.example.com, *" {
		t.Fatalf("EnvProjection 应回显进程环境变量兜底值，实际=%v", proj["CORS_ALLOW_ORIGINS"])
	}

	cases := []struct {
		name       string
		method     string
		origin     string
		wantStatus int
		wantAllow  bool
	}{
		{"case_and_port_match", http.MethodOptions, "https://old.example.com:8443", http.StatusNoContent, true},
		{"get_allowed_headers", http.MethodGet, "https://mobile.example.com", http.StatusOK, true},
		{"wrong_port_denied", http.MethodOptions, "https://old.example.com:9443", http.StatusForbidden, false},
		{"wrong_scheme_denied", http.MethodOptions, "http://mobile.example.com", http.StatusForbidden, false},
		{"wildcard_never_allows_unknown", http.MethodOptions, "https://evil.example.com", http.StatusForbidden, false},
		{"illegal_scheme_javascript", http.MethodOptions, "javascript:alert(1)", http.StatusForbidden, false},
		{"illegal_scheme_file", http.MethodOptions, "file:///etc/passwd", http.StatusForbidden, false},
		{"null_origin_denied", http.MethodOptions, "null", http.StatusForbidden, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://127.0.0.1:3000/api/v1/system/env", nil)
			req.Header.Set("Origin", tc.origin)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status=%d want=%d", rec.Code, tc.wantStatus)
			}
			if rec.Header().Get("Vary") != "Origin" {
				t.Fatalf("带 Origin 的响应必须含 Vary: Origin，实际=%q", rec.Header().Get("Vary"))
			}
			acao := rec.Header().Get("Access-Control-Allow-Origin")
			acac := rec.Header().Get("Access-Control-Allow-Credentials")
			if tc.wantAllow {
				if acao != tc.origin || acac != "true" {
					t.Fatalf("应放行并带凭证头，acao=%q acac=%q", acao, acac)
				}
			} else if acao != "" || acac != "" {
				t.Fatalf("拒绝来源不得下发 ACAO/ACAC，acao=%q acac=%q", acao, acac)
			}
		})
	}

	// 2. DB 显式收缩白名单（JSON 数组）：旧域名即使仍在 os.Getenv 中也必须被立即撤销！
	if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{
		"CORS_ALLOW_ORIGINS": `["https://mobile.example.com/"]`,
	}); err != nil {
		t.Fatal(err)
	}
	reqRevoked := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:3000/api/v1/system/env", nil)
	reqRevoked.Header.Set("Origin", "https://old.example.com:8443")
	recRevoked := httptest.NewRecorder()
	handler.ServeHTTP(recRevoked, reqRevoked)
	if recRevoked.Code != http.StatusForbidden || recRevoked.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("DB 收缩白名单后旧 env 域名必须失效，status=%d acao=%q", recRevoked.Code, recRevoked.Header().Get("Access-Control-Allow-Origin"))
	}

	reqKept := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:3000/api/v1/system/env", nil)
	reqKept.Header.Set("Origin", "https://mobile.example.com")
	recKept := httptest.NewRecorder()
	handler.ServeHTTP(recKept, reqKept)
	if recKept.Code != http.StatusNoContent || recKept.Header().Get("Access-Control-Allow-Origin") != "https://mobile.example.com" {
		t.Fatalf("DB 保留的域名应继续放行，status=%d acao=%q", recKept.Code, recKept.Header().Get("Access-Control-Allow-Origin"))
	}

	// 3. DB 显式清空（""）：所有外部域名全部撤销，且 EnvProjection 反映为空字符串
	if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{"CORS_ALLOW_ORIGINS": ""}); err != nil {
		t.Fatal(err)
	}
	projCleared, err := cfgMgr.EnvProjection(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if projCleared["CORS_ALLOW_ORIGINS"] != "" {
		t.Fatalf("DB 清空后 EnvProjection 应返回空串而非 env 旧值，实际=%v", projCleared["CORS_ALLOW_ORIGINS"])
	}
	reqAfterClear := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:3000/api/v1/system/env", nil)
	reqAfterClear.Header.Set("Origin", "https://mobile.example.com")
	recAfterClear := httptest.NewRecorder()
	handler.ServeHTTP(recAfterClear, reqAfterClear)
	if recAfterClear.Code != http.StatusForbidden || recAfterClear.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("DB 清空后 env 白名单不得继续放行，status=%d acao=%q", recAfterClear.Code, recAfterClear.Header().Get("Access-Control-Allow-Origin"))
	}

	// 4. nil Server / nil Config 降级路径安全不 panic
	var nilSrv *Server
	reqNil := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3000/api/v1/system/env", nil)
	if !nilSrv.isAllowedCORSOrigin(reqNil, "https://mobile.example.com") {
		t.Fatalf("nil Server 应降级读取进程环境变量白名单")
	}
	t.Setenv("CORS_ALLOW_ORIGINS", "   ")
	if nilSrv.isAllowedCORSOrigin(reqNil, "https://mobile.example.com") {
		t.Fatalf("空白环境变量不应放行外部 Origin")
	}
}
