package api

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func assertNearFloat(t *testing.T, label string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s: got %.4f, want %.4f (±%.4f)", label, got, want, tol)
	}
}

// TestGY2C_GY41_MultiCloudRateLimitClearAndZeroRestoresDefaults 正向回归 GY-41（原 G01K3-09）：
// 当 U115StrmConfig 中 api_qps 或 downurl_qps 被清空或设为 0 时，热更新必须对全部受管云盘客户端
// （115 / 139 / 光鸭）将对应维度恢复为各自默认速率，同时保留另一未清空维度的自定义值。
func TestGY2C_GY41_MultiCloudRateLimitClearAndZeroRestoresDefaults(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "gy2c_gy41_rate_reset.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	c115 := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
	t.Cleanup(c115.Close)
	c139 := cloud139.NewClient(cloud139.Config{StorageSlug: "u139"})
	cGy := cloudguangya.NewClient(cloudguangya.Config{})

	srv := &Server{
		deps: Dependencies{
			DB:           database,
			Cloud115:     c115,
			Cloud139:     c139,
			CloudGuangya: cGy,
		},
	}

	want139Def := float64(time.Second) / float64(180*time.Millisecond)
	want115DefAPI := cloud115.DefaultAPIQPS
	want115DefDL := cloud115.DefaultDownURLQPS
	wantGyDef := 2.0

	// 1. 先下发自定义多云限速 1.5 / 1.2，确认三端均热生效
	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"api_qps":     1.5,
		"downurl_qps": 1.2,
	}); err != nil {
		t.Fatal(err)
	}
	srv.reloadPhase2OnConfigChange(ctx, "U115StrmConfig")

	_, a115, d115, _ := c115.RuntimePolicy()
	a139, d139 := c139.RateLimits()
	aGy, dGy := cGy.RateLimits()
	assertNearFloat(t, "115 custom api", a115, 1.5, 0.02)
	assertNearFloat(t, "115 custom downurl", d115, 1.2, 0.02)
	assertNearFloat(t, "139 custom api", a139, 1.5, 0.02)
	assertNearFloat(t, "139 custom downurl", d139, 1.2, 0.02)
	assertNearFloat(t, "guangya custom api", aGy, 1.5, 0.02)
	assertNearFloat(t, "guangya custom downurl", dGy, 1.2, 0.02)

	// 2. 清空 U115StrmConfig：三端必须全部恢复各自默认速率（不再残留 1.5 / 1.2）
	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	srv.reloadPhase2OnConfigChange(ctx, "U115StrmConfig")

	_, a115, d115, _ = c115.RuntimePolicy()
	a139, d139 = c139.RateLimits()
	aGy, dGy = cGy.RateLimits()
	assertNearFloat(t, "115 cleared api", a115, want115DefAPI, 0.02)
	assertNearFloat(t, "115 cleared downurl", d115, want115DefDL, 0.02)
	assertNearFloat(t, "139 cleared api", a139, want139Def, 0.05)
	assertNearFloat(t, "139 cleared downurl", d139, want139Def, 0.05)
	assertNearFloat(t, "guangya cleared api", aGy, wantGyDef, 0.02)
	assertNearFloat(t, "guangya cleared downurl", dGy, wantGyDef, 0.02)

	// 3. 部分清空（保留 api_qps=3.0，将 downurl_qps 设为 0），即使 DB 存在旧 Env:U115_DOWNURL_QPS 也不得被劫持
	if err := database.SetConfig(ctx, "Env:U115_DOWNURL_QPS", "1.4"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"api_qps":     3.0,
		"downurl_qps": 0,
	}); err != nil {
		t.Fatal(err)
	}
	srv.reloadPhase2OnConfigChange(ctx, "U115StrmConfig")

	_, a115, d115, _ = c115.RuntimePolicy()
	a139, d139 = c139.RateLimits()
	aGy, dGy = cGy.RateLimits()
	assertNearFloat(t, "115 partial-zero api", a115, 3.0, 0.02)
	assertNearFloat(t, "115 partial-zero downurl", d115, want115DefDL, 0.02)
	assertNearFloat(t, "139 partial-zero api", a139, 3.0, 0.05)
	assertNearFloat(t, "139 partial-zero downurl", d139, want139Def, 0.05)
	assertNearFloat(t, "guangya partial-zero api", aGy, 3.0, 0.02)
	assertNearFloat(t, "guangya partial-zero downurl", dGy, wantGyDef, 0.02)

	// 4. 反向部分清空（api_qps=0，保留 downurl_qps=1.8）：仅 api_qps 恢复默认，downurl_qps 保持 1.8
	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"api_qps":     "0",
		"downurl_qps": 1.8,
	}); err != nil {
		t.Fatal(err)
	}
	srv.reloadPhase2OnConfigChange(ctx, "U115StrmConfig")

	_, a115, d115, _ = c115.RuntimePolicy()
	a139, d139 = c139.RateLimits()
	aGy, dGy = cGy.RateLimits()
	assertNearFloat(t, "115 reverse partial-zero api", a115, want115DefAPI, 0.02)
	assertNearFloat(t, "115 reverse partial-zero downurl", d115, 1.8, 0.02)
	assertNearFloat(t, "139 reverse partial-zero api", a139, want139Def, 0.05)
	assertNearFloat(t, "139 reverse partial-zero downurl", d139, 1.8, 0.05)
	assertNearFloat(t, "guangya reverse partial-zero api", aGy, wantGyDef, 0.02)
	assertNearFloat(t, "guangya reverse partial-zero downurl", dGy, 1.8, 0.02)
}

// TestGY2C_GY43_MaskHelpersExactMatch 验证云盘掩码辅助函数仅匹配系统实际生成的掩码格式，
// 不再因裸 strings.Contains(s, "******") 误拒包含连续星号的合法长凭据。
func TestGY2C_GY43_MaskHelpersExactMatch(t *testing.T) {
	realMasks := []string{
		"******",
		"  ******  ",
		config.MaskSecretValue("12345678"),
		config.MaskSecretValue("gy_old_refresh_token_123456"),
		config.MaskSecretValue("Basic dGVzdF9hdXRoX3Rva2Vu"),
		"ab******yz",
	}
	for _, m := range realMasks {
		if !isMaskedCloudPlaceholder(m) {
			t.Fatalf("isMaskedCloudPlaceholder(%q) = false, want true", m)
		}
		if !isMaskedCloudSecret(m) {
			t.Fatalf("isMaskedCloudSecret(%q) = false, want true", m)
		}
	}

	// 空字符串：isMaskedCloudSecret 视为无有效凭据(true)，isMaskedCloudPlaceholder 绝不视作脱敏占位(false)
	if isMaskedCloudPlaceholder("") || isMaskedCloudPlaceholder("   ") {
		t.Fatal("isMaskedCloudPlaceholder must return false for empty/whitespace")
	}
	if !isMaskedCloudSecret("") || !isMaskedCloudSecret("   ") {
		t.Fatal("isMaskedCloudSecret must return true for empty/whitespace")
	}

	validStarSecrets := []string{
		"gy_live******secret_token_999",
		"prefix******",
		"******suffix",
		"a******b",
		"ab******123",
		"UID=123; CID=abc******xyz; SEID=999",
		"Basic dGVzdA******token==",
	}
	for _, s := range validStarSecrets {
		if isMaskedCloudPlaceholder(s) {
			t.Fatalf("isMaskedCloudPlaceholder(%q) = true, must not misclassify valid secret containing stars", s)
		}
		if isMaskedCloudSecret(s) {
			t.Fatalf("isMaskedCloudSecret(%q) = true, must not misclassify valid secret containing stars", s)
		}
	}
}

// TestGY2C_GY43_StoragesSaveAllowsStarSecretsAndPreservesRealMasks 正向回归 GY-43（原 G02_GEM_05）：
// 1. 新建光鸭存储时传入含连续 ****** 的合法新 refresh_token 不再被 HTTP 422 拒绝，且正确落库与热生效；
// 2. 编辑换号为另一条含 ****** 的合法新凭据时不再被静默回填为旧凭据；
// 3. 回传系统真实掩码占位符（"******" 或 MaskSecretValue(cur)）仍正确保留原凭据；
// 4. 新增无匹配项却提交真实掩码占位符仍被 HTTP 422 拦截（保住 BUG-264）。
func TestGY2C_GY43_StoragesSaveAllowsStarSecretsAndPreservesRealMasks(t *testing.T) {
	ctx := context.Background()
	srv, database, boot, _, cleanup := newStage2SecurityServer(t, "gy2c_gy43_tok", nil)
	defer cleanup()

	gyCli := cloudguangya.NewClient(cloudguangya.Config{AllowAnyHost: true})
	srv.deps.CloudGuangya = gyCli

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	// 1. 新建光鸭存储并传入含连续六个星号的合法新 refresh_token
	starRefreshToken1 := "gy_live******secret_token_999"
	resp, raw := batch2BPostJSON(t, ts.URL, "/api/v1/system/setting/Storages", adminJWT, []map[string]any{
		{
			"id":   "st_gy_star",
			"type": "guangya",
			"name": "光鸭云盘",
			"config": map[string]any{
				"refresh_token": starRefreshToken1,
			},
		},
	})
	if resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte(`"success":true`)) {
		t.Fatalf("create with valid star-containing token should succeed, got %d body=%s", resp.StatusCode, string(raw))
	}
	if got := gyCli.SnapshotCredential().RefreshToken; got != starRefreshToken1 {
		t.Fatalf("runtime client refresh_token = %q, want %q", got, starRefreshToken1)
	}

	// 2. 编辑保存时回传系统真实脱敏掩码（MaskSecretValue），必须保留原真实凭据
	resp, raw = batch2BPostJSON(t, ts.URL, "/api/v1/system/setting/Storages", adminJWT, []map[string]any{
		{
			"id":   "st_gy_star",
			"type": "guangya",
			"name": "光鸭云盘-改名",
			"config": map[string]any{
				"refresh_token": config.MaskSecretValue(starRefreshToken1),
			},
		},
	})
	if resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte(`"success":true`)) {
		t.Fatalf("save with real masked placeholder failed: %d %s", resp.StatusCode, string(raw))
	}
	if got := gyCli.SnapshotCredential().RefreshToken; got != starRefreshToken1 {
		t.Fatalf("real masked placeholder round-trip lost secret: got %q, want %q", got, starRefreshToken1)
	}

	// 3. 换绑为另一条同样含连续 ****** 的新合法凭据，不得被静默回填为旧值
	starRefreshToken2 := "gy_next******rotated_token_888"
	resp, raw = batch2BPostJSON(t, ts.URL, "/api/v1/system/setting/Storages", adminJWT, []map[string]any{
		{
			"id":   "st_gy_star",
			"type": "guangya",
			"name": "光鸭云盘-改名",
			"config": map[string]any{
				"refresh_token": starRefreshToken2,
			},
		},
	})
	if resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte(`"success":true`)) {
		t.Fatalf("rotate to new star-containing token failed: %d %s", resp.StatusCode, string(raw))
	}
	if got := gyCli.SnapshotCredential().RefreshToken; got != starRefreshToken2 {
		t.Fatalf("expected runtime client updated to %q, got %q", starRefreshToken2, got)
	}
	rawStorages, ok, err := database.GetConfig(ctx, "Storages")
	if err != nil || !ok {
		t.Fatalf("get Storages: ok=%v err=%v", ok, err)
	}
	b, _ := json.Marshal(rawStorages)
	if !strings.Contains(string(b), starRefreshToken2) || strings.Contains(string(b), starRefreshToken1) {
		t.Fatalf("DB Storages should store rotated star token %q, got %s", starRefreshToken2, string(b))
	}

	// 4. 新增无历史匹配项却传入真实掩码占位符（"******" 或 10 字节 "XX******YY"）仍应被 422 阻断
	for _, maskVal := range []string{"******", "gy******88"} {
		resp, raw = batch2BPostJSON(t, ts.URL, "/api/v1/system/setting/Storages", adminJWT, []map[string]any{
			{
				"id":   "st_gy_new_invalid",
				"type": "guangya",
				"name": "新增非法掩码盘",
				"config": map[string]any{
					"refresh_token": maskVal,
				},
			},
		})
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("unresolved real mask %q on new item should be rejected with 422, got %d body=%s", maskVal, resp.StatusCode, string(raw))
		}
	}
}
