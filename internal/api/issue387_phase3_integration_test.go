package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

const phase3LivePluginSource = `package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type liveGuardPlugin struct {
	host *pluginsdk.HostClient
}

func (p *liveGuardPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion:       1,
		Runtime:          pluginsdk.RuntimeBinary,
		ID:               "Phase3LiveGuard",
		StorageNamespace: "Phase3LiveGuard",
		Name:             "Phase3 Live Guard",
		Version:          "1.0.0",
		Binary:           "phase3-guard",
		Order:            10,
		Permissions: []string{
			pluginsdk.PermSubscribeRead,
			pluginsdk.PermSubscribeWrite,
			pluginsdk.PermKVRead,
			pluginsdk.PermKVWrite,
		},
		Hooks: []string{
			pluginsdk.HookSubscribeCompletionCheck,
			pluginsdk.HookPluginDataReset,
		},
	}
}

func (p *liveGuardPlugin) Init(_ context.Context, host *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.host = host
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *liveGuardPlugin) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return pluginsdk.OK(nil)
}

func (p *liveGuardPlugin) Stop(_ context.Context) error { return nil }

func (p *liveGuardPlugin) OnSubscribeCompletionCheck(ctx context.Context, req pluginsdk.SubscribeCompletionCheckRequest) (pluginsdk.SubscribeCompletionCheckResponse, error) {
	stateP := "P"
	if _, err := p.host.UpdateSubscribe(ctx, pluginsdk.UpdateSubscribeRequest{
		ID:    req.Subscribe.SubscribeID,
		State: &stateP,
	}); err != nil {
		return pluginsdk.SubscribeCompletionCheckResponse{}, err
	}
	_ = p.host.KVSet(ctx, "managed_sub_id", strconv.FormatInt(req.Subscribe.SubscribeID, 10))
	return pluginsdk.SubscribeCompletionCheckResponse{
		Cancel: true,
		Source: "Phase3LiveGuard",
		Reason: "reverse updated to pending via HostClient",
	}, nil
}

func (p *liveGuardPlugin) OnPluginDataReset(ctx context.Context, _ pluginsdk.PluginDataResetRequest) (pluginsdk.PluginDataResetResponse, error) {
	var rawVal any
	found, err := p.host.KVGet(ctx, "managed_sub_id", &rawVal)
	if err != nil || !found {
		return pluginsdk.PluginDataResetResponse{OK: true, RestoredCount: 0}, nil
	}
	subID, convErr := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(rawVal)), 10, 64)
	if convErr != nil || subID <= 0 {
		return pluginsdk.PluginDataResetResponse{OK: true, RestoredCount: 0}, nil
	}
	stateR := "R"
	if _, uerr := p.host.UpdateSubscribe(ctx, pluginsdk.UpdateSubscribeRequest{
		ID:    subID,
		State: &stateR,
	}); uerr != nil {
		return pluginsdk.PluginDataResetResponse{OK: false, Message: uerr.Error()}, nil
	}
	return pluginsdk.PluginDataResetResponse{
		OK:            true,
		Message:       "restored managed subscribe to R",
		RestoredCount: 1,
	}, nil
}

func main() {
	if err := pluginsdk.Serve(&liveGuardPlugin{}); err != nil {
		os.Exit(1)
	}
}
`

func buildPhase3LivePluginBinary(t *testing.T, outBin string) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repoRoot: %v", err)
	}
	srcDir := t.TempDir()
	mainPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainPath, []byte(phase3LivePluginSource), 0o644); err != nil {
		t.Fatalf("write plugin main.go: %v", err)
	}
	cmd := exec.Command("go", "build", "-o", outBin, mainPath)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, bErr := cmd.CombinedOutput(); bErr != nil {
		t.Fatalf("编译 Phase 3 测试插件二进制失败: %v\n%s", bErr, string(out))
	}
}

// TestIssue387Phase3_EndToEnd_CompletionCheckReverseWriteAndPluginResetNoDeadlock 验证真实跨进程双向 UDS 闭环：
// 1. 真实子进程插件在 subscribe.completion_check 回调中经 HostClient 反向调用 PUT /host/v1/subscribes/{id} 写订阅零死锁；
// 2. 管理员调用 POST /api/v1/plugin/{id}/reset 时，宿主先触发目标插件 plugin.data.reset 前置同步回调，
//    插件在回调中读 KV 并经 HostClient 将托管 P 态订阅恢复为 R 态，随后宿主清空插件配置/KV 数据并成功重启。
func TestIssue387Phase3_EndToEnd_CompletionCheckReverseWriteAndPluginResetNoDeadlock(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	pluginsDir := filepath.Join(tmp, "plugins")
	plugDir := filepath.Join(pluginsDir, "Phase3LiveGuard")
	_ = os.MkdirAll(plugDir, 0o755)

	binPath := filepath.Join(plugDir, "phase3-guard")
	buildPhase3LivePluginBinary(t, binPath)

	manifestYAML := `api_version: 1
runtime: binary
id: Phase3LiveGuard
storage_namespace: Phase3LiveGuard
name: Phase3 Live Guard
version: 1.0.0
binary: phase3-guard
order: 10
permissions:
  - subscribe:read
  - subscribe:write
  - kv:read
  - kv:write
hooks:
  - subscribe.completion_check
  - plugin.data.reset
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmp,
		LogDir:                           filepath.Join(tmp, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmp, "phase3_e2e.db"),
		DBWALEnable:                      true,
		SecretKey:                        "phase3_e2e_secret_key_0123456789",
		ResourceSecretKey:                "phase3_e2e_res_secret_key_0123456789",
		APIToken:                         "phase3_e2e_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	if err := database.SetConfig(ctx, "PluginGrants:Phase3LiveGuard", map[string]any{
		"plugin_id":  "Phase3LiveGuard",
		"version":    "1.0.0",
		"granted":    []string{"subscribe:read", "subscribe:write", "kv:read", "kv:write"},
		"granted_at": time.Now().UTC().Format(time.RFC3339),
		"granted_by": "admin",
	}); err != nil {
		t.Fatalf("seed grants: %v", err)
	}

	cfgMgr := config.NewManager(boot, database)
	logs, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	defer logs.Close(ctx)

	bus := eventbus.New(64)
	defer bus.Close()
	lru := cache.NewShardedLRU(128, 4)
	authSvc := auth.NewService(boot, database, logs, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}

	subLock := keylock.NewSubscribeLock()
	subRepo := chain.NewDBSubscribeRepository(database)
	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		Config:        cfgMgr,
		DB:            database,
		Logs:          logs,
		Bus:           bus,
		SubscribeRepo: subRepo,
	})

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:                 pluginsDir,
		ConfigDir:                  tmp,
		CoreVersion:                "v2.0.0-go",
		Superuser:                  boot.Superuser,
		ProxySignSecret:            []byte(boot.ResourceSecretKey),
		SyncHookTimeout:            4 * time.Second,
		PluginDataResetHookTimeout: 4 * time.Second,
	}, caps)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:                subRepo,
		Events:              bus,
		SubLock:             subLock,
		CompletionCheckHook: mgr,
		EpisodesRefreshHook: mgr,
		Logger:              logs.Logger(domain.ScopeSubscribe),
	})
	BindPluginSubscribeChain(caps, subChain)

	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := mgr.StartPlugin(ctx, "Phase3LiveGuard"); err != nil {
		t.Fatalf("StartPlugin: %v", err)
	}

	subID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:              "Phase3 E2E Show",
		Year:              "2025",
		Type:              domain.MediaTypeTV,
		TMDBID:            88001,
		Season:            1,
		State:             chain.SubscribeStateRunning,
		TotalEpisode:      2,
		StartEpisode:      1,
		LackEpisode:       1,
		CompletedEpisodes: []int{1},
		MissingEpisodes:   map[string][]int{"1": {2}},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe: %v", err)
	}

	// 1. 触发入库第 2 集 -> 跨进程触发 subscribe.completion_check -> 子进程反向调用 PUT /host/v1/subscribes/{id} 置 P（零死锁）
	if err := subChain.HandleIngestEvent(ctx, chain.TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      88001,
		Title:       "Phase3 E2E Show",
		MediaType:   domain.MediaTypeTV,
		Season:      1,
		Episodes:    []int{2},
	}); err != nil {
		t.Fatalf("HandleIngestEvent: %v", err)
	}
	afterVeto, err := subRepo.GetSubscribe(ctx, subID)
	if err != nil || afterVeto == nil {
		t.Fatalf("被否决后订阅必须保留在活跃表，actual=%+v err=%v", afterVeto, err)
	}
	if afterVeto.State != chain.SubscribeStatePending {
		t.Fatalf("插件反向 PUT 后订阅应为 P 态，实际=%q", afterVeto.State)
	}
	if _, found, _ := database.GetPluginData(ctx, "Phase3LiveGuard", "managed_sub_id"); !found {
		t.Fatalf("期望插件已在私有 KV 写入 managed_sub_id")
	}

	// 2. 通过真实 HTTP 路由 POST /api/v1/plugin/Phase3LiveGuard/reset 触发数据重置
	adminUser, _ := database.GetUserByName(ctx, "admin")
	adminJWT, err := authSvc.CreateToken(
		adminUser.ID, adminUser.Name, adminUser.IsSuperuser, 2,
		auth.PurposeAuthentication,
		auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword),
		time.Hour,
	)
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}

	srv := NewServer(Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Logs:           logs,
		Cache:          lru,
		Bus:            bus,
		Auth:           authSvc,
		SubscribeChain: subChain,
		SubscribeRepo:  subRepo,
		PluginHost:     mgr,
		PluginManager:  mgr,
	})
	BindPluginAPIServer(caps, srv)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/Phase3LiveGuard/reset", bytes.NewReader(nil))
	req.Header.Set("Authorization", "Bearer "+adminJWT)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/plugin/Phase3LiveGuard/reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	var respBody APIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &respBody); err != nil || !respBody.Success {
		t.Fatalf("重置接口期望 success=true，实际=%s err=%v", rec.Body.String(), err)
	}

	// 3. 验证插件在数据清空前已成功将托管的 P 态订阅恢复为 R 态，且插件自身 KV 已被宿主彻底清空
	afterReset, err := subRepo.GetSubscribe(ctx, subID)
	if err != nil || afterReset == nil || afterReset.State != chain.SubscribeStateRunning {
		t.Fatalf("plugin.data.reset 回调应已将托管 P 态订阅恢复为 R 态，实际=%+v err=%v", afterReset, err)
	}
	if _, found, _ := database.GetPluginData(ctx, "Phase3LiveGuard", "managed_sub_id"); found {
		t.Fatalf("重置插件后命名空间 KV 必须已被彻底清空")
	}
}
