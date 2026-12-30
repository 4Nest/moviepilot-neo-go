package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func setupIssue603APIEnv(t *testing.T) (
	*Server,
	*db.DB,
	*chain.DBSubscribeRepository,
	*chain.SubscribeChain,
	*eventbus.Bus,
	pluginhost.Capabilities,
	string,
) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             6030,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "issue603_api.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue603_api_secret_key_for_unit_test_01",
		ResourceSecretKey:                "issue603_api_res_secret_for_unit_test_01",
		APIToken:                         "issue603_api_token_for_unit_test_01",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("logging manager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	bus := eventbus.New(32)
	t.Cleanup(bus.Close)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:    subRepo,
		SubLock: keylock.NewSubscribeLock(),
		Events:  bus,
	})
	srv := NewServer(Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Auth:           authSvc,
		Bus:            bus,
		Logs:           logMgr,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	token, _ := loginUserTokens(t, ts.URL, "admin", "Admin@2026!")
	caps := NewPluginCapabilities(database, logMgr, bus, nil, nil, subChain, subRepo, nil)
	return srv, database, subRepo, subChain, bus, caps, token
}

func doIssue603Req(t *testing.T, srv *Server, token, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	return rr
}

func TestIssue603_DefaultConfigAndSubscribeAPIValidationTriState(t *testing.T) {
	srv, _, repo, _, _, _, token := setupIssue603APIEnv(t)
	ctx := context.Background()

	// 1. 默认订阅配置 API 校验（合法非负整数 vs 非法值）
	for _, tc := range []struct {
		key      string
		val      any
		wantCode int
	}{
		{"DefaultMovieSubscribeConfig", map[string]any{"best_version_timeout_days": 14}, http.StatusOK},
		{"DefaultTvSubscribeConfig", map[string]any{"best_version_timeout_days": 0}, http.StatusOK},
		{"DefaultMovieSubscribeConfig", map[string]any{"best_version_timeout_days": -1}, http.StatusUnprocessableEntity},
		{"DefaultTvSubscribeConfig", map[string]any{"best_version_timeout_days": 1.5}, http.StatusUnprocessableEntity},
		{"DefaultMovieSubscribeConfig", map[string]any{"best_version_timeout_days": "bad"}, http.StatusUnprocessableEntity},
		{"DefaultTvSubscribeConfig", map[string]any{"best_version_timeout_days": true}, http.StatusUnprocessableEntity},
	} {
		rr := doIssue603Req(t, srv, token, http.MethodPost, "/api/v1/system/setting/"+tc.key, tc.val)
		if rr.Code != tc.wantCode {
			t.Fatalf("setting %s val=%v: want HTTP %d, got %d body=%s", tc.key, tc.val, tc.wantCode, rr.Code, rr.Body.String())
		}
	}

	// 2. 新建单订阅：非法负值拒绝 400
	badAdd := doIssue603Req(t, srv, token, http.MethodPost, "/api/v1/subscribe", map[string]any{
		"name":                      "Invalid Timeout Movie",
		"type":                      "电影",
		"tmdbid":                    603101,
		"best_version":              true,
		"best_version_timeout_days": -3,
	})
	if badAdd.Code != http.StatusBadRequest {
		t.Fatalf("negative best_version_timeout_days must return 400, got %d body=%s", badAdd.Code, badAdd.Body.String())
	}

	// 3. 新建单订阅：留空 -> nil（沿用全局默认，即使全局已设 14 也不固化）
	addInherit := doIssue603Req(t, srv, token, http.MethodPost, "/api/v1/subscribe", map[string]any{
		"name":         "Inherit Movie",
		"type":         "电影",
		"tmdbid":       603102,
		"best_version": true,
	})
	if addInherit.Code != http.StatusOK {
		t.Fatalf("create inherit sub failed: %d %s", addInherit.Code, addInherit.Body.String())
	}
	var addResp struct {
		Success bool             `json:"success"`
		Data    map[string]int64 `json:"data"`
	}
	_ = json.Unmarshal(addInherit.Body.Bytes(), &addResp)
	subID := addResp.Data["id"]
	sub, err := repo.GetSubscribe(ctx, subID)
	if err != nil || sub == nil || sub.BestVersionTimeoutDays != nil {
		t.Fatalf("expected nil best_version_timeout_days for inherit, got %+v err=%v", sub, err)
	}

	// 4. PUT 更新为显式 0（本订阅不限）-> 保持 &0
	putZero := doIssue603Req(t, srv, token, http.MethodPut, "/api/v1/subscribe/", map[string]any{
		"id":                        subID,
		"best_version_timeout_days": 0,
	})
	if putZero.Code != http.StatusOK {
		t.Fatalf("put zero failed: %d %s", putZero.Code, putZero.Body.String())
	}
	sub, _ = repo.GetSubscribe(ctx, subID)
	if sub.BestVersionTimeoutDays == nil || *sub.BestVersionTimeoutDays != 0 {
		t.Fatalf("expected explicit 0 override, got %v", sub.BestVersionTimeoutDays)
	}

	// 5. PUT 更新为正数 21 -> 保持 &21
	putPos := doIssue603Req(t, srv, token, http.MethodPut, "/api/v1/subscribe/", map[string]any{
		"id":                        subID,
		"best_version_timeout_days": 21,
	})
	if putPos.Code != http.StatusOK {
		t.Fatalf("put 21 failed: %d %s", putPos.Code, putPos.Body.String())
	}
	sub, _ = repo.GetSubscribe(ctx, subID)
	if sub.BestVersionTimeoutDays == nil || *sub.BestVersionTimeoutDays != 21 {
		t.Fatalf("expected 21 override, got %v", sub.BestVersionTimeoutDays)
	}

	// 6. PUT 传 null 清空回继承默认（nil）
	putNil := doIssue603Req(t, srv, token, http.MethodPut, "/api/v1/subscribe/", map[string]any{
		"id":                        subID,
		"best_version_timeout_days": nil,
	})
	if putNil.Code != http.StatusOK {
		t.Fatalf("put nil failed: %d %s", putNil.Code, putNil.Body.String())
	}
	sub, _ = repo.GetSubscribe(ctx, subID)
	if sub.BestVersionTimeoutDays != nil {
		t.Fatalf("expected nil after clearing override, got %d", *sub.BestVersionTimeoutDays)
	}

	// 7. 尝试通过通用 PUT 篡改洗版计时运行态 note 键或 archive_reason 必须返回 422
	badRuntimePut := doIssue603Req(t, srv, token, http.MethodPut, "/api/v1/subscribe/", map[string]any{
		"id":             subID,
		"archive_reason": "best_version_timeout",
		"note": map[string]any{
			"best_version_started_at": "2020-01-01T00:00:00Z",
		},
	})
	if badRuntimePut.Code != http.StatusUnprocessableEntity {
		t.Fatalf("mutating protected timer keys must return 422, got %d body=%s", badRuntimePut.Code, badRuntimePut.Body.String())
	}
}

func TestIssue603_StatusEndpointFreezesAndResumesTimer(t *testing.T) {
	srv, _, repo, _, _, _, token := setupIssue603APIEnv(t)
	ctx := context.Background()

	startedAt := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339)
	subID, err := repo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:              "Status Freeze Movie",
		Type:              domain.MediaTypeMovie,
		TMDBID:            603201,
		State:             chain.SubscribeStateRunning,
		BestVersion:       true,
		CompletedEpisodes: []int{0},
		Note: map[string]any{
			chain.NoteKeyBestVersionStartedAt: startedAt,
			"preserve_other":                  "ok",
		},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// 暂停 -> 写入 paused_at 并累计 elapsed_seconds
	rrPause := doIssue603Req(t, srv, token, http.MethodPut, "/api/v1/subscribe/status/1?state=S", nil)
	if rrPause.Code != http.StatusOK {
		t.Fatalf("pause status failed: %d %s", rrPause.Code, rrPause.Body.String())
	}
	pausedSub, _ := repo.GetSubscribe(ctx, subID)
	if pausedSub.State != chain.SubscribeStatePaused {
		t.Fatalf("expected state=S, got %s", pausedSub.State)
	}
	if pausedSub.Note[chain.NoteKeyBestVersionPausedAt] == nil {
		t.Fatalf("expected paused_at persisted in note, got %+v", pausedSub.Note)
	}
	if pausedSub.Note["preserve_other"] != "ok" {
		t.Fatalf("existing note key lost on pause: %+v", pausedSub.Note)
	}

	// 恢复 -> 清除 paused_at 并保留 elapsed_seconds
	rrResume := doIssue603Req(t, srv, token, http.MethodPut, "/api/v1/subscribe/status/1?state=R", nil)
	if rrResume.Code != http.StatusOK {
		t.Fatalf("resume status failed: %d %s", rrResume.Code, rrResume.Body.String())
	}
	resumedSub, _ := repo.GetSubscribe(ctx, subID)
	if resumedSub.State != chain.SubscribeStateRunning {
		t.Fatalf("expected state=R, got %s", resumedSub.State)
	}
	if _, stillPaused := resumedSub.Note[chain.NoteKeyBestVersionPausedAt]; stillPaused {
		t.Fatalf("paused_at should be cleared on resume: %+v", resumedSub.Note)
	}
}

func TestIssue603_OpenAPIAndPluginDTOAndRefreshRoute(t *testing.T) {
	srv, _, repo, _, bus, caps, token := setupIssue603APIEnv(t)
	ctx := context.Background()

	// 1. OpenAPI 规范包含 best_version_timeout_days
	rrSpec := doIssue603Req(t, srv, token, http.MethodGet, "/api/v1/openapi.json", nil)
	if rrSpec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/openapi.json failed: %d %s", rrSpec.Code, rrSpec.Body.String())
	}
	if !strings.Contains(rrSpec.Body.String(), `"best_version_timeout_days"`) {
		t.Fatalf("OpenAPI spec missing best_version_timeout_days field")
	}

	// 2. 插件 CRUD DTO：创建带自定义天数 -> 读取 -> 更新为 0 -> 清空回 nil
	crud, ok := caps.Subscribes.(pluginhost.SubscribeCRUDGateway)
	if !ok {
		t.Fatalf("caps.Subscribes missing SubscribeCRUDGateway")
	}
	days10 := 10
	tmdb := 603301
	created, err := crud.CreateSubscribe(ctx, "test-plugin", pluginsdk.CreateSubscribeRequest{
		Title:                  "Plugin Timeout Movie",
		Type:                   "电影",
		TMDBID:                 &tmdb,
		BestVersion:            1,
		BestVersionTimeoutDays: &days10,
		Username:               "admin",
		SkipIntercept:          true,
	})
	if err != nil || !created.Success || created.Subscribe == nil || created.Subscribe.BestVersionTimeoutDays == nil || *created.Subscribe.BestVersionTimeoutDays != 10 {
		t.Fatalf("plugin CreateSubscribe unexpected result: %+v err=%v", created, err)
	}

	days0 := 0
	updatedZero, err := crud.UpdateSubscribe(ctx, "test-plugin", created.SubscribeID, pluginsdk.UpdateSubscribeRequest{
		ID:                        created.SubscribeID,
		BestVersionTimeoutDays:    &days0,
		BestVersionTimeoutDaysSet: true,
	})
	if err != nil || updatedZero.Subscribe == nil || updatedZero.Subscribe.BestVersionTimeoutDays == nil || *updatedZero.Subscribe.BestVersionTimeoutDays != 0 {
		t.Fatalf("plugin UpdateSubscribe(0) unexpected: %+v err=%v", updatedZero, err)
	}

	updatedNil, err := crud.UpdateSubscribe(ctx, "test-plugin", created.SubscribeID, pluginsdk.UpdateSubscribeRequest{
		ID:                        created.SubscribeID,
		BestVersionTimeoutDays:    nil,
		BestVersionTimeoutDaysSet: true,
	})
	if err != nil || updatedNil.Subscribe == nil || updatedNil.Subscribe.BestVersionTimeoutDays != nil {
		t.Fatalf("plugin UpdateSubscribe(nil) should reset to inherit default, got %+v err=%v", updatedNil, err)
	}

	// 3. 通过 GET /api/v1/subscribe/refresh 触发洗版超时归档，校验响应、历史列表与插件事件载荷
	days2 := 2
	sub, _ := repo.GetSubscribe(ctx, created.SubscribeID)
	sub.BestVersionTimeoutDays = &days2
	sub.CompletedEpisodes = []int{0}
	sub.Note = map[string]any{
		chain.NoteKeyBestVersionStartedAt: time.Now().UTC().Add(-72 * time.Hour).Format(time.RFC3339),
	}
	if err := repo.SaveSubscribe(ctx, sub); err != nil {
		t.Fatalf("prepare timed out sub: %v", err)
	}

	evCh := make(chan map[string]any, 1)
	unsub := bus.Subscribe(domain.EventSubscribeComplete, func(_ context.Context, ev domain.Event) {
		raw, _ := json.Marshal(ev.Payload)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		select {
		case evCh <- m:
		default:
		}
	})
	defer unsub()

	rrRefresh := doIssue603Req(t, srv, token, http.MethodGet, "/api/v1/subscribe/refresh", nil)
	if rrRefresh.Code != http.StatusOK {
		t.Fatalf("subscribe refresh failed: %d %s", rrRefresh.Code, rrRefresh.Body.String())
	}
	var refResp struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rrRefresh.Body.Bytes(), &refResp)
	if refResp.Data["timeout_archived"] != float64(1) {
		t.Fatalf("expected timeout_archived=1 in refresh response, got %+v", refResp.Data)
	}

	// 校验插件历史列表返回 archive_reason 与 best_version_timeout_days
	histPageReader, ok := caps.Subscribes.(pluginhost.SubscribeHistoryPageReader)
	if !ok {
		t.Fatalf("caps.Subscribes missing SubscribeHistoryPageReader")
	}
	page, err := histPageReader.ListSubscribeHistoryPage(ctx, pluginsdk.ListSubscribeHistoryRequest{Page: 1, Count: 10})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("expected 1 plugin subscribe history item, page=%+v err=%v", page, err)
	}
	if page.Items[0].ArchiveReason != chain.ArchiveReasonBestVersionTimeout ||
		page.Items[0].BestVersionTimeoutDays == nil || *page.Items[0].BestVersionTimeoutDays != 2 {
		t.Fatalf("unexpected plugin history item fields: %+v", page.Items[0])
	}

	select {
	case completeEvPay := <-evCh:
		if completeEvPay["archive_reason"] != chain.ArchiveReasonBestVersionTimeout {
			t.Fatalf("expected EventSubscribeComplete archive_reason=%q, got %v", chain.ArchiveReasonBestVersionTimeout, completeEvPay["archive_reason"])
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for EventSubscribeComplete")
	}
}
