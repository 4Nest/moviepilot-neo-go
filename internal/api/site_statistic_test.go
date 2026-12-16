package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestSiteTestLivenessAndCircuitResetUpdatesStatistic(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "user.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	logMgr, err := logging.NewManager(logging.Config{LogDir: filepath.Join(tmpDir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	boot := &config.BootstrapConfig{
		SecretKey:         "test-site-stat-secret-key-32-bytes",
		ResourceSecretKey: "test-site-stat-res-key-32-bytes",
		Superuser:         "admin",
		SuperuserPassword: "AdminPassword123!",
	}
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	user, err := database.GetUserByName(ctx, "admin")
	if err != nil || user == nil {
		t.Fatalf("获取管理员失败: %v", err)
	}
	jwtTok, err := authSvc.CreateToken(user.ID, user.Name, true, 2, auth.PurposeAuthentication, auth.ComputePasswordFingerprint(boot.SecretKey, user.HashedPassword), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// 构造可响应 200 的本地公开站点用于测活
	liveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer liveSrv.Close()

	bus := eventbus.New(64)
	defer bus.Close()
	sentinel := indexer.NewSiteHealthSentinel(bus)
	siteChain := chain.NewSiteChain(nil, nil, sentinel, nil, nil)

	srv := api.NewServer(api.Dependencies{
		DB:           database,
		Auth:         authSvc,
		Logs:         logMgr,
		SiteChain:    siteChain,
		SiteSentinel: sentinel,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. 写入站点并模拟旧 Python 库遗留的异常 sitestatistic(lst_state=1) + 内存熔断态
	siteRow, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "馒头",
		Domain:   "m-team.cc",
		URL:      liveSrv.URL,
		Public:   1,
		IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(ctx,
		`INSERT INTO sitestatistic (domain, success, fail, seconds, lst_state, lst_mod_date) VALUES (?, ?, ?, ?, ?, ?)`,
		"m-team.cc", 0, 2, 1, 1, "2026-12-15 10:00:00",
	); err != nil {
		t.Fatal(err)
	}
	sentinel.RecordFailure(ctx, "m-team.cc", "HTTP 403", true)

	// 2. 测活前：GET /api/v1/site/statistic 应同时反映 lst_state=1 与 circuit_open=true
	fetchStats := func() []map[string]any {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/site/statistic", nil)
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /site/statistic 状态码=%d", resp.StatusCode)
		}
		var out []map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	before := fetchStats()
	if len(before) != 1 || before[0]["lst_state"] != float64(1) || before[0]["circuit_open"] != true {
		t.Fatalf("测活前应展示 lst_state=1 且 circuit_open=true，实际=%+v", before)
	}

	// 3. 手动测活成功：应同步将 sitestatistic.lst_state 归零并清除熔断
	reqTest, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/site/test/"+strconv.FormatInt(siteRow.ID, 10), nil)
	reqTest.Header.Set("Authorization", "Bearer "+jwtTok)
	respTest, err := http.DefaultClient.Do(reqTest)
	if err != nil {
		t.Fatal(err)
	}
	defer respTest.Body.Close()
	var testRes struct {
		Success bool `json:"success"`
	}
	if err := json.NewDecoder(respTest.Body).Decode(&testRes); err != nil || !testRes.Success {
		t.Fatalf("GET /site/test 应返回 success=true，实际 err=%v res=%+v", err, testRes)
	}

	afterTest := fetchStats()
	if len(afterTest) != 1 {
		t.Fatalf("测活后应有 1 条站点统计，实际=%+v", afterTest)
	}
	if afterTest[0]["lst_state"] != float64(0) {
		t.Fatalf("测活成功后 lst_state 应为 0，实际=%+v", afterTest[0])
	}
	if afterTest[0]["success"] != float64(1) {
		t.Fatalf("测活成功后 success 应递增为 1，实际=%+v", afterTest[0])
	}
	if open, _ := afterTest[0]["circuit_open"].(bool); open {
		t.Fatalf("测活成功后 circuit_open 应被清除，实际=%+v", afterTest[0])
	}

	// 4. 再次触发失败熔断后调 POST /api/v1/site/circuit/reset，也应同步将 sitestatistic.lst_state 归零
	if err := database.RecordSiteStatistic(ctx, "m-team.cc", false, 2, "timeout"); err != nil {
		t.Fatal(err)
	}
	sentinel.RecordFailure(ctx, "m-team.cc", "timeout", true)

	reqReset, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/site/circuit/reset", nil)
	reqReset.Header.Set("Authorization", "Bearer "+jwtTok)
	respReset, err := http.DefaultClient.Do(reqReset)
	if err != nil {
		t.Fatal(err)
	}
	respReset.Body.Close()
	if respReset.StatusCode != http.StatusOK {
		t.Fatalf("POST /site/circuit/reset 期望 200，实际=%d", respReset.StatusCode)
	}

	afterReset := fetchStats()
	if len(afterReset) != 1 || afterReset[0]["lst_state"] != float64(0) {
		t.Fatalf("解除熔断后 lst_state 应归零，实际=%+v", afterReset)
	}
	if open, _ := afterReset[0]["circuit_open"].(bool); open {
		t.Fatalf("解除熔断后 circuit_open 应为 false，实际=%+v", afterReset[0])
	}
}
