package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

// TestBatch4B_R09_05_WorkflowSimulateAndRSSGatewaySSRFProtection 验证 H20-R09-05：
// 1. POST /api/v1/workflow/simulate 拒绝全局 API_TOKEN（401/403）；
// 2. 交互式管理员 JWT 调用 live_dry_run 访问未配置回环地址或 IMDS 时，workflowRSSGateway 拦截 SSRF（0 hits）；
// 3. 管理员在 DB sites 表中显式配置的本地仿真站点（精确匹配 host:port）允许拉取 RSS，但 302 跳转至未配置回环或 IMDS 仍被阻断；
// 4. 即使将 IMDS 写入 DB sites 表，也永久阻断。
func TestBatch4B_R09_05_WorkflowSimulateAndRSSGatewaySSRFProtection(t *testing.T) {
	ctx := context.Background()
	const apiToken = "batch4b_ssrf_global_token_placeholder"

	var unconfiguredHits atomic.Int32
	unconfiguredSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unconfiguredHits.Add(1)
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>internal</title><item><title>SecretInternalItem</title></item></channel></rss>`)
	}))
	defer unconfiguredSrv.Close()

	var configuredHits atomic.Int32
	configuredSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rss":
			configuredHits.Add(1)
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>sim-site</title><item><title>ConfiguredSimMovie 2026 1080p</title><link>http://example.invalid/item/1</link></item></channel></rss>`)
		case "/redirect-internal":
			http.Redirect(w, r, unconfiguredSrv.URL+"/secret", http.StatusFound)
		case "/redirect-imds":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer configuredSrv.Close()

	tmpDir := t.TempDir()
	envContent := "HOST=127.0.0.1\nPORT=13879\nSECRET_KEY=batch4b_ssrf_secret_placeholder\nRESOURCE_SECRET_KEY=batch4b_ssrf_res_placeholder\nAPI_TOKEN=" + apiToken + "\nSUPERUSER=admin\nSUPERUSER_PASSWORD=Batch4bAdminPass!\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "app.env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}
	app, err := BuildApp(ctx, AppOptions{
		ConfigDir:               tmpDir,
		EchoStderr:              false,
		DisablePlugins:          true,
		DisableTelegramPolling:  true,
		ScheduleSearchDelayFunc: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatalf("BuildApp 失败: %v", err)
	}
	ts := httptest.NewServer(app.APIServer.Handler())
	defer func() {
		ts.Close()
		_ = RunDeterministicShutdown(app.ShutdownStepsFor(nil))
	}()

	adminUser, err := app.DB.GetUserByName(ctx, "admin")
	if err != nil || adminUser == nil {
		t.Fatalf("查询 admin 失败: %v", err)
	}
	adminFP := auth.ComputePasswordFingerprint(app.Bootstrap.SecretKey, adminUser.HashedPassword)
	adminJWT, err := app.Auth.CreateToken(adminUser.ID, adminUser.Name, adminUser.IsSuperuser, 2, auth.PurposeAuthentication, adminFP, 30*time.Minute)
	if err != nil {
		t.Fatalf("签发 admin JWT 失败: %v", err)
	}

	doSim := func(jwtTok, key string, rssURL string) (int, string) {
		simBody := map[string]any{
			"trigger_type": "manual",
			"scenario":     "live_dry_run",
			"actions": []map[string]any{
				{
					"id":   "rss1",
					"type": "FetchRssAction",
					"data": map[string]any{"url": rssURL},
				},
			},
			"flows": []any{},
		}
		b, _ := json.Marshal(simBody)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/workflow/simulate", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if jwtTok != "" {
			req.Header.Set("Authorization", "Bearer "+jwtTok)
		}
		if key != "" {
			req.Header.Set("X-API-KEY", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}

	// 1. API_TOKEN 严禁调用 simulate(live_dry_run)
	statusTok, bodyTok := doSim("", apiToken, unconfiguredSrv.URL+"/internal-feed")
	if statusTok != http.StatusForbidden && statusTok != http.StatusUnauthorized {
		t.Fatalf("API_TOKEN 调用 /workflow/simulate 应被拒绝(401/403)，实际=%d body=%s", statusTok, bodyTok)
	}
	if unconfiguredHits.Load() != 0 {
		t.Fatalf("API_TOKEN 被拒后回环服务器不得收到请求，实际 hits=%d", unconfiguredHits.Load())
	}

	// 2. 交互式管理员 JWT 访问未配置回环地址与 IMDS：必须被 workflowRSSGateway SSRF 防护拦截
	statusUnconf, bodyUnconf := doSim(adminJWT, "", unconfiguredSrv.URL+"/internal-feed")
	if statusUnconf != http.StatusOK {
		t.Fatalf("交互式管理员请求应返回 200 推演结果，实际=%d body=%s", statusUnconf, bodyUnconf)
	}
	if unconfiguredHits.Load() != 0 {
		t.Fatalf("未配置回环地址必须被 SSRF 策略拦截，实际 hits=%d", unconfiguredHits.Load())
	}
	if strings.Contains(bodyUnconf, "SecretInternalItem") {
		t.Fatalf("模拟响应不得泄露内网服务内容: %s", bodyUnconf)
	}

	// 3. 管理员将仿真站点写入 DB sites 表后，精确匹配该站点 host:port 允许正常抓取，但跨域重定向至其他内网/IMDS 仍被拦截
	if _, err := app.DB.UpsertSite(ctx, &db.SiteRow{
		Name:     "SimSite",
		Domain:   "sim.local.test",
		URL:      configuredSrv.URL,
		RSS:      configuredSrv.URL + "/rss",
		Pri:      1,
		IsActive: true,
	}); err != nil {
		t.Fatalf("UpsertSite 失败: %v", err)
	}

	gw := &workflowRSSGateway{database: app.DB}
	items, err := gw.FetchRSS(ctx, workflow.RSSRequest{URL: configuredSrv.URL + "/rss", Timeout: 5})
	if err != nil || len(items) != 1 || items[0].Title != "ConfiguredSimMovie 2026 1080p" {
		t.Fatalf("DB 已配置仿真站点应正常拉取 RSS，实际 items=%+v err=%v", items, err)
	}
	if configuredHits.Load() != 1 {
		t.Fatalf("期望已配置站点被访问 1 次，实际=%d", configuredHits.Load())
	}

	if _, err := gw.FetchRSS(ctx, workflow.RSSRequest{URL: configuredSrv.URL + "/redirect-internal", Timeout: 5}); !errors.Is(err, notify.ErrSSRFBlocked) {
		t.Fatalf("已配置站点 302 跳转至未配置回环端口必须被 SSRF 阻断，实际 err=%v", err)
	}
	if unconfiguredHits.Load() != 0 {
		t.Fatalf("302 跳转拦截后未配置回环目标不得收到请求，实际 hits=%d", unconfiguredHits.Load())
	}
	if _, err := gw.FetchRSS(ctx, workflow.RSSRequest{URL: configuredSrv.URL + "/redirect-imds", Timeout: 5}); !errors.Is(err, notify.ErrSSRFBlocked) {
		t.Fatalf("302 跳转至 IMDS 必须被 SSRF 阻断，实际 err=%v", err)
	}

	// 4. 即使将 IMDS 写入 DB sites 表，依然永久阻断
	if _, err := app.DB.UpsertSite(ctx, &db.SiteRow{
		Name:     "BadIMDSSite",
		Domain:   "169.254.169.254",
		URL:      "http://169.254.169.254",
		RSS:      "http://169.254.169.254/latest/meta-data/",
		Pri:      2,
		IsActive: true,
	}); err != nil {
		t.Fatalf("UpsertSite IMDS 失败: %v", err)
	}
	if _, err := gw.FetchRSS(ctx, workflow.RSSRequest{URL: "http://169.254.169.254/latest/meta-data/", Timeout: 3}); !errors.Is(err, notify.ErrSSRFBlocked) {
		t.Fatalf("IMDS 地址即使在 DB sites 中也必须永久被 SSRF 阻断，实际 err=%v", err)
	}
}

// TestBatch4B_FE6c803_WorkflowSubscribeGatewayForwardsFilterGroups 验证 [FE-6c8-03] 生产网关透传：
// workflowSubscribeGateway.Add 将 SubscribeAddRequest.FilterGroups 正确写入持久化订阅记录。
func TestBatch4B_FE6c803_WorkflowSubscribeGatewayForwardsFilterGroups(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	envContent := "HOST=127.0.0.1\nPORT=13880\nSECRET_KEY=batch4b_sub_secret_placeholder\nRESOURCE_SECRET_KEY=batch4b_sub_res_placeholder\nAPI_TOKEN=batch4b_sub_api_placeholder\nSUPERUSER=admin\nSUPERUSER_PASSWORD=Batch4bAdminPass!\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "app.env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}
	app, err := BuildApp(ctx, AppOptions{
		ConfigDir:               tmpDir,
		EchoStderr:              false,
		DisablePlugins:          true,
		DisableTelegramPolling:  true,
		ScheduleSearchDelayFunc: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatalf("BuildApp 失败: %v", err)
	}
	defer func() {
		_ = RunDeterministicShutdown(app.ShutdownStepsFor(nil))
	}()

	season := 1
	subItem, err := app.APIServer.Deps().WorkflowEngine.Deps.Subscribe.Add(ctx, workflow.SubscribeAddRequest{
		Media: domain.MediaInfo{
			Title:  "Batch4BFilterGroupShow",
			Year:   "2026",
			Type:   domain.MediaTypeTV,
			TMDBID: 665544,
			Season: &season,
		},
		Username:     "admin",
		FilterGroups: []string{"strict-4k", "free-only"},
	})
	if err != nil || subItem == nil || subItem.ID <= 0 {
		t.Fatalf("workflowSubscribeGateway.Add 失败: item=%+v err=%v", subItem, err)
	}
	subRepo := chain.NewDBSubscribeRepository(app.DB)
	stored, err := subRepo.GetSubscribe(ctx, subItem.ID)
	if err != nil || stored == nil {
		t.Fatalf("查询新建订阅失败: %v", err)
	}
	want := []string{"strict-4k", "free-only"}
	if !reflect.DeepEqual(stored.FilterGroups, want) {
		t.Fatalf("期望持久化 FilterGroups=%v，实际=%v", want, stored.FilterGroups)
	}
}
