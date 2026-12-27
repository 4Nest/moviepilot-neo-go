package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue387Phase1_SubscribeRoutesAndAdapterPublishLifecycleEvents(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	const apiToken = "issue387_phase1_api_token"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3898,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "issue387_phase1.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue387_phase1_secret_001",
		ResourceSecretKey:                "issue387_phase1_res_001",
		APIToken:                         apiToken,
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

	lru := cache.NewShardedLRU(64, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}

	subLock := keylock.NewSubscribeLock()
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:    subRepo,
		SubLock: subLock,
		Events:  bus,
	})

	srv := api.NewServer(api.Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Cache:          lru,
		Bus:            bus,
		Auth:           authSvc,
		Logs:           logMgr,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "Admin@2026!")
	loginResp, err := http.PostForm(ts.URL+"/api/v1/login/access-token", form)
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: resp=%v err=%v", loginResp, err)
	}
	var loginBody struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(loginResp.Body).Decode(&loginBody); err != nil {
		loginResp.Body.Close()
		t.Fatalf("decode login response: %v", err)
	}
	loginResp.Body.Close()

	var (
		mu     sync.Mutex
		events []domain.Event
	)
	unsub := bus.SubscribeAll(func(_ context.Context, ev domain.Event) {
		if ev.Type == domain.EventSubscribeModified || ev.Type == domain.EventSubscribeDeleted {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
	})
	defer unsub()

	drainEvents := func() []domain.Event {
		_ = bus.WaitIdle(ctx)
		mu.Lock()
		defer mu.Unlock()
		out := append([]domain.Event(nil), events...)
		events = nil
		return out
	}

	// 先创建一条测试订阅
	subID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "生命周期测试剧",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       55001,
		Season:       1,
		State:        chain.SubscribeStateRunning,
		TotalEpisode: 12,
		LackEpisode:  6,
		SavePath:     "/downloads/tv/lifecycle",
		BestVersion:  false,
		Username:     "admin",
	})
	if err != nil {
		t.Fatalf("CreateSubscribe: %v", err)
	}

	doReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var reader *bytes.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			reader = bytes.NewReader(b)
		} else {
			reader = bytes.NewReader(nil)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+loginBody.AccessToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	// 1. PUT /api/v1/subscribe/{id} -> 应发布 subscribe.modified 且包含更新后的摘要字段
	respPut := doReq(http.MethodPut, "/api/v1/subscribe/"+strconv.FormatInt(subID, 10), map[string]any{
		"total_episode": 16,
		"best_version":  true,
	})
	if respPut.StatusCode != http.StatusOK {
		t.Fatalf("PUT subscribe status=%d", respPut.StatusCode)
	}
	evs := drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeModified {
		t.Fatalf("PUT subscribe 应发布 1 条 subscribe.modified，实际=%+v", evs)
	}
	putMap, ok := evs[0].Payload.(map[string]any)
	if !ok {
		t.Fatalf("subscribe.modified payload 类型异常: %T", evs[0].Payload)
	}
	putSub, ok := putMap["subscribe_info"].(*chain.SubscribeRecord)
	if !ok || putSub == nil || putSub.ID != subID || putSub.TotalEpisode != 16 || !putSub.BestVersion || putSub.Name != "生命周期测试剧" {
		t.Fatalf("PUT subscribe.modified subscribe_info 摘要不完整: %+v", putMap)
	}

	// 2. PUT /api/v1/subscribe/status/{id}?state=P -> 应发布 subscribe.modified 且 state=P
	respStatus := doReq(http.MethodPut, "/api/v1/subscribe/status/"+strconv.FormatInt(subID, 10)+"?state=P", nil)
	if respStatus.StatusCode != http.StatusOK {
		t.Fatalf("PUT subscribe status code=%d", respStatus.StatusCode)
	}
	evs = drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeModified {
		t.Fatalf("PUT status 应发布 1 条 subscribe.modified，实际=%+v", evs)
	}
	stMap := evs[0].Payload.(map[string]any)
	stSub, _ := stMap["subscribe_info"].(*chain.SubscribeRecord)
	if stSub == nil || stSub.State != "P" || stSub.TMDBID != 55001 || stSub.Season != 1 {
		t.Fatalf("PUT status subscribe.modified subscribe_info 摘要不完整: %+v", stMap)
	}

	// 3. POST /api/v1/subscribe/{id}/clear-progress -> 应发布 subscribe.modified
	respClear := doReq(http.MethodPost, "/api/v1/subscribe/"+strconv.FormatInt(subID, 10)+"/clear-progress", nil)
	if respClear.StatusCode != http.StatusOK {
		t.Fatalf("POST clear-progress code=%d", respClear.StatusCode)
	}
	evs = drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeModified {
		t.Fatalf("POST clear-progress 应发布 1 条 subscribe.modified，实际=%+v", evs)
	}

	// 4. DELETE /api/v1/subscribe/{id} -> 应发布 subscribe.deleted 且携带完整 subscribe_info
	respDel := doReq(http.MethodDelete, "/api/v1/subscribe/"+strconv.FormatInt(subID, 10), nil)
	if respDel.StatusCode != http.StatusOK {
		t.Fatalf("DELETE subscribe code=%d", respDel.StatusCode)
	}
	evs = drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeDeleted {
		t.Fatalf("DELETE subscribe 应发布 1 条 subscribe.deleted，实际=%+v", evs)
	}
	delMap := evs[0].Payload.(map[string]any)
	delSub, _ := delMap["subscribe_info"].(*chain.SubscribeRecord)
	if delSub == nil || delSub.ID != subID || delSub.Name != "生命周期测试剧" || delSub.TMDBID != 55001 || delSub.Username != "admin" {
		t.Fatalf("DELETE subscribe.deleted subscribe_info 摘要不完整: %+v", delMap)
	}

	// 5. 插件订阅适配器 SetSubscribeState / RemoveSubscribes / DeleteUserSubscribes 也应广播完整生命周期事件
	caps := api.NewPluginCapabilities(database, logMgr, bus, nil, nil, subChain, subRepo, nil)
	ctrl, ok := caps.Subscribes.(interface {
		SetSubscribeState(ctx context.Context, req pluginsdk.SetSubscribeStateRequest) (*pluginsdk.SetSubscribeStateResponse, error)
		RemoveSubscribes(ctx context.Context, ids []int64) (*pluginsdk.RemoveSubscribesResponse, error)
	})
	if !ok {
		t.Fatalf("caps.Subscribes 未实现 SubscribeControlGateway")
	}

	subID2, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name: "插件改态测试", Year: "2026", Type: domain.MediaTypeMovie, TMDBID: 55002, State: chain.SubscribeStateRunning, Username: "alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	subID3, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name: "插件按用户删测试", Year: "2026", Type: domain.MediaTypeMovie, TMDBID: 55003, State: chain.SubscribeStateRunning, Username: "alice",
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ctrl.SetSubscribeState(ctx, pluginsdk.SetSubscribeStateRequest{IDs: []int64{subID2}, State: "S"}); err != nil {
		t.Fatalf("SetSubscribeState: %v", err)
	}
	evs = drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeModified {
		t.Fatalf("SetSubscribeState 应发布 1 条 subscribe.modified，实际=%+v", evs)
	}

	if _, err := ctrl.RemoveSubscribes(ctx, []int64{subID2}); err != nil {
		t.Fatalf("RemoveSubscribes: %v", err)
	}
	evs = drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeDeleted {
		t.Fatalf("RemoveSubscribes 应发布 1 条 subscribe.deleted，实际=%+v", evs)
	}

	if _, err := caps.Subscribes.DeleteUserSubscribes(ctx, "alice"); err != nil {
		t.Fatalf("DeleteUserSubscribes: %v", err)
	}
	evs = drainEvents()
	if len(evs) != 1 || evs[0].Type != domain.EventSubscribeDeleted {
		t.Fatalf("DeleteUserSubscribes 应发布 1 条 subscribe.deleted (subID=%d)，实际=%+v", subID3, evs)
	}
}
