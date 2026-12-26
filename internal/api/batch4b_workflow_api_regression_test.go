package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

type batch4BStubRSS struct {
	calls atomic.Int32
}

func (r *batch4BStubRSS) FetchRSS(context.Context, workflow.RSSRequest) ([]workflow.RSSItem, error) {
	r.calls.Add(1)
	return []workflow.RSSItem{
		{
			Title:     "Sample.Movie.2026.1080p",
			Link:      "https://example.invalid/t/101?passkey=secret-demo-101",
			Enclosure: "https://example.invalid/dl/101.torrent?passkey=secret-demo-101",
			Size:      2 << 30,
		},
		{
			Title:     "Sample.Movie.2026.2160p",
			Link:      "https://example.invalid/t/102?passkey=secret-demo-102",
			Enclosure: "https://example.invalid/dl/102.torrent?passkey=secret-demo-102",
			Size:      4 << 30,
		},
	}, nil
}

type batch4BStubRecognizer struct{}

func (batch4BStubRecognizer) Parse(_ context.Context, title, _ string, _ []string, _ bool) (*domain.ParsedMedia, error) {
	return &domain.ParsedMedia{Title: title, Type: domain.MediaTypeMovie, Year: "2026"}, nil
}

func (batch4BStubRecognizer) ParseBatch(_ context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	out := make([]*domain.ParsedMedia, len(items))
	for i, it := range items {
		out[i] = &domain.ParsedMedia{Title: it.Title, Type: domain.MediaTypeMovie, Year: "2026"}
	}
	return out, nil
}

type batch4BStubMedia struct{}

func (batch4BStubMedia) RecognizeByMeta(_ context.Context, meta *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return &domain.MediaInfo{Title: meta.Title, Type: domain.MediaTypeMovie, Year: "2026", TMDBID: 8888}, nil
}
func (batch4BStubMedia) RecognizeByPath(context.Context, string) (*domain.ParsedMedia, *domain.MediaInfo, error) {
	return nil, nil, nil
}
func (batch4BStubMedia) ScrapeMetadata(context.Context, workflow.FileItem, *domain.ParsedMedia, *domain.MediaInfo) error {
	return nil
}
func (batch4BStubMedia) MediaExists(context.Context, *domain.MediaInfo) (*workflow.ExistMediaInfo, error) {
	return &workflow.ExistMediaInfo{}, nil
}
func (batch4BStubMedia) FetchRanking(context.Context, string) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (batch4BStubMedia) FetchCustomAPI(context.Context, string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type batch4BStubDownloader struct {
	mu           sync.Mutex
	failDownload bool
	addedTitles  []string
}

func (d *batch4BStubDownloader) DownloadSingle(_ context.Context, req workflow.DownloadAddRequest) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failDownload {
		return "", errors.New("downloader temporarily offline")
	}
	d.addedTitles = append(d.addedTitles, req.Torrent.TorrentInfo.Title)
	return "hash-" + strconv.Itoa(len(d.addedTitles)), nil
}

func (d *batch4BStubDownloader) ListTorrents(context.Context, []string, string) ([]workflow.DownloadTask, error) {
	return nil, nil
}

type batch4BCountAction struct {
	calls *atomic.Int32
}

func (a *batch4BCountAction) Type() string                 { return "Batch4BCountAction" }
func (a *batch4BCountAction) Name() string                 { return "计数节点" }
func (a *batch4BCountAction) Description() string          { return "测试计数节点" }
func (a *batch4BCountAction) Contract() workflow.ActionContract { return workflow.ActionContract{} }
func (a *batch4BCountAction) DefaultData() map[string]any  { return map[string]any{} }
func (a *batch4BCountAction) Execute(_ context.Context, req workflow.ActionRequest) workflow.ActionResult {
	a.calls.Add(1)
	return workflow.ActionResult{Success: true, Done: true, Message: "ok", Context: req.Context}
}

func newBatch4BAPITestServer(t *testing.T, deps *workflow.ActionDeps, customActions ...workflow.ActionHandler) (http.Handler, *db.DB, *eventbus.Bus, *scheduler.Scheduler, *workflow.Engine, string, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	const apiToken = "batch4b_test_api_token_placeholder"
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3819,
		ConfigDir:                tmpDir,
		LogDir:                   filepath.Join(tmpDir, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmpDir, "batch4b.db"),
		DBWALEnable:              true,
		SecretKey:                "batch4b_secret_key_placeholder",
		ResourceSecretKey:        "batch4b_res_secret_key_placeholder",
		APIToken:                 apiToken,
		Superuser:                "admin",
		SuperuserPassword:        "Admin@2026!",
		AccessTokenExpireMinutes: 60,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(context.Background()) })

	bus := eventbus.New(64)
	t.Cleanup(func() { bus.Close() })
	lru := cache.NewShardedLRU(128, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	if deps == nil {
		deps = &workflow.ActionDeps{}
	}
	deps.Logger = logMgr.Logger(domain.ScopeWorkflow)
	wfReg := workflow.NewRegistry()
	for _, h := range customActions {
		wfReg.Register(h)
	}
	wfEngine := workflow.NewEngine(wfReg, deps)
	wfSim := workflow.NewSimulator(wfReg, deps)
	sched := scheduler.New(scheduler.Options{})
	t.Cleanup(func() { _ = sched.Stop(context.Background()) })

	srv := NewServer(Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Logs:           logMgr,
		Cache:          lru,
		Bus:            bus,
		Auth:           authSvc,
		WorkflowEngine: wfEngine,
		WorkflowSim:    wfSim,
		Scheduler:      sched,
	})
	adminU, err := database.GetUserByName(ctx, "admin")
	if err != nil || adminU == nil {
		t.Fatalf("GetUserByName(admin) failed: %v", err)
	}
	adminFP := auth.ComputePasswordFingerprint(boot.SecretKey, adminU.HashedPassword)
	tok, err := authSvc.CreateToken(adminU.ID, adminU.Name, adminU.IsSuperuser, 2, auth.PurposeAuthentication, adminFP, 60*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return srv.Handler(), database, bus, sched, wfEngine, tok, apiToken
}

func doBatch4BReq(t *testing.T, h http.Handler, method, path, jwtToken, apiKey, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if jwtToken != "" {
		req.Header.Set("Authorization", "Bearer "+jwtToken)
	}
	if apiKey != "" {
		req.Header.Set("X-API-KEY", apiKey)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// TestBatch4B_R09_01_ResumeFromBeginFalsePreservesCompactedSanitizedContextAndOutputs 验证 H20-R09-01：
// 首次运行上游成功、下游失败后落盘保留脱敏且受体积约束的业务上下文与 execution_state.outputs；
// from_begin=false 断点续跑跳过已成功上游节点，同时下游完整接收 2 条上游种子并真实下载成功。
func TestBatch4B_R09_01_ResumeFromBeginFalsePreservesCompactedSanitizedContextAndOutputs(t *testing.T) {
	rss := &batch4BStubRSS{}
	dl := &batch4BStubDownloader{failDownload: true}
	h, database, _, _, _, adminJWT, _ := newBatch4BAPITestServer(t, &workflow.ActionDeps{
		RSS:        rss,
		Recognizer: batch4BStubRecognizer{},
		Media:      batch4BStubMedia{},
		Download:   dl,
	})

	createPayload := `{
		"name": "rss-to-download-resume",
		"trigger_type": "manual",
		"actions": [
			{"id": "rss1", "type": "FetchRssAction", "name": "抓取RSS", "data": {"url": "https://example.invalid/rss"}},
			{"id": "dl1", "type": "AddDownloadAction", "name": "添加下载", "data": {}}
		],
		"flows": [
			{"id": "f1", "source": "rss1", "target": "dl1"}
		]
	}`
	rrCreate := doBatch4BReq(t, h, http.MethodPost, "/api/v1/workflow", adminJWT, "", createPayload)
	if rrCreate.Code != http.StatusOK {
		t.Fatalf("创建工作流失败: %d %s", rrCreate.Code, rrCreate.Body.String())
	}
	var createResp struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rrCreate.Body.Bytes(), &createResp)
	wfID := strconv.FormatInt(createResp.Data.ID, 10)

	// 第 1 次运行：rss1 成功抓取 2 条种子，dl1 离线失败 -> state='F'
	rrRun1 := doBatch4BReq(t, h, http.MethodPost, "/api/v1/workflow/"+wfID+"/run?from_begin=true", adminJWT, "", "")
	if rrRun1.Code != http.StatusOK {
		t.Fatalf("首次运行失败: %d %s", rrRun1.Code, rrRun1.Body.String())
	}
	rowAfterFail, err := database.GetWorkflowByID(context.Background(), createResp.Data.ID)
	if err != nil || rowAfterFail == nil || rowAfterFail.State != "F" {
		t.Fatalf("期望首次运行失败落盘 state='F'，实际=%+v err=%v", rowAfterFail, err)
	}
	if _, hasTorrents := rowAfterFail.Context["torrents"]; !hasTorrents {
		t.Fatalf("落盘 Context 必须保留紧凑后的 torrents 供断点恢复")
	}
	if _, hasOutputs := rowAfterFail.ExecutionState["outputs"]; !hasOutputs {
		t.Fatalf("落盘 ExecutionState 必须保留紧凑后的 outputs 供断点恢复回填 NodeOutputs")
	}
	// 验证脱敏落盘：敏感 passkey 严禁以明文落库
	persistedJSON, _ := json.Marshal(rowAfterFail.Context)
	if strings.Contains(string(persistedJSON), "secret-demo-101") {
		t.Fatalf("落盘 Context 不得包含未脱敏的 passkey 明文")
	}

	// 修复下载器后断点恢复 from_begin=false
	dl.mu.Lock()
	dl.failDownload = false
	dl.mu.Unlock()

	rrResume := doBatch4BReq(t, h, http.MethodPost, "/api/v1/workflow/"+wfID+"/run?from_begin=false", adminJWT, "", "")
	if rrResume.Code != http.StatusOK {
		t.Fatalf("断点恢复请求失败: %d %s", rrResume.Code, rrResume.Body.String())
	}
	var resumeResp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(rrResume.Body.Bytes(), &resumeResp)
	if !resumeResp.Success {
		t.Fatalf("断点恢复应成功，实际 message=%s", resumeResp.Message)
	}
	if rss.calls.Load() != 1 {
		t.Fatalf("断点恢复应跳过已成功上游节点 rss1（calls=1），实际=%d", rss.calls.Load())
	}
	dl.mu.Lock()
	addedCount := len(dl.addedTitles)
	dl.mu.Unlock()
	if addedCount != 2 {
		t.Fatalf("断点恢复后下游应真实消费全部 2 条上游种子，实际=%d", addedCount)
	}
	rowAfterResume, _ := database.GetWorkflowByID(context.Background(), createResp.Data.ID)
	if rowAfterResume == nil || rowAfterResume.State != "S" {
		t.Fatalf("断点恢复完成后终态应为 S，实际=%+v", rowAfterResume)
	}
}

// TestBatch4B_R09_04_UnsyncTriggerBumpsGenPreventsEventSubscriptionLeak 验证 H20-R09-04：
// UnsyncWorkflowTrigger 无条件递增 hub.gen[id]，即使与并发 syncWorkflowEventSubscription 的锁外窗口交错，
// 也能彻底阻断过期 EventBus 订阅回写泄漏。
func TestBatch4B_R09_04_UnsyncTriggerBumpsGenPreventsEventSubscriptionLeak(t *testing.T) {
	_, database, bus, sched, engine, _, _ := newBatch4BAPITestServer(t, nil)
	ctx := context.Background()

	created, err := database.CreateWorkflow(ctx, &db.WorkflowRow{
		Name:        "event-no-leak-wf",
		TriggerType: "event",
		EventType:   "batch4b.event.old",
		State:       "W",
		Actions:     []any{map[string]any{"id": "n1", "type": "NoteAction", "name": "备注"}},
	})
	if err != nil || created == nil {
		t.Fatalf("CreateWorkflow 失败: %v", err)
	}

	SyncWorkflowTrigger(ctx, database, sched, engine, bus, created, nil)
	hub := getOrCreateWorkflowEventHub(bus, false)
	if hub == nil {
		t.Fatal("期望 workflowEventHub 已初始化")
	}

	inUnsub := make(chan struct{})
	releaseUnsub := make(chan struct{})
	hub.mu.Lock()
	origEnt, ok := hub.entries[created.ID]
	if !ok || origEnt.unsub == nil {
		hub.mu.Unlock()
		t.Fatal("期望初次注册后 hub.entries 包含订阅")
	}
	origUnsub := origEnt.unsub
	origEnt.unsub = func() {
		close(inUnsub)
		<-releaseUnsub
		origUnsub()
	}
	hub.entries[created.ID] = origEnt
	genBefore := hub.gen[created.ID]
	hub.mu.Unlock()

	updatedRow := *created
	updatedRow.EventType = "batch4b.event.new"
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		SyncWorkflowTrigger(ctx, database, sched, engine, bus, &updatedRow, nil)
	}()

	<-inUnsub
	if err := database.UpdateWorkflowStateOnly(ctx, created.ID, "P"); err != nil {
		t.Fatal(err)
	}
	UnsyncWorkflowTrigger(sched, bus, created.ID)

	hub.mu.Lock()
	genAfterUnsync := hub.gen[created.ID]
	hub.mu.Unlock()
	if genAfterUnsync <= genBefore+1 {
		t.Fatalf("UnsyncWorkflowTrigger 必须递增代际以超越并发同步的 expectedGen=%d，实际 gen=%d", genBefore+1, genAfterUnsync)
	}

	close(releaseUnsub)
	select {
	case <-syncDone:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 SyncWorkflowTrigger 完成超时")
	}

	hub.mu.Lock()
	leakedEnt, stillRegistered := hub.entries[created.ID]
	hub.mu.Unlock()
	if stillRegistered {
		t.Fatalf("已暂停并摘除的工作流不得泄漏残留 EventBus 订阅: %+v", leakedEnt)
	}
}

// TestBatch4B_R09_05_SimulateRejectsAPITokenRequiresInteractiveAdmin 验证 H20-R09-05（鉴权边界）：
// POST /api/v1/workflow/simulate 仅允许交互式管理员会话，严禁全局 API_TOKEN 触发。
func TestBatch4B_R09_05_SimulateRejectsAPITokenRequiresInteractiveAdmin(t *testing.T) {
	h, _, _, _, _, adminJWT, apiToken := newBatch4BAPITestServer(t, nil)
	body := `{"trigger_type":"manual","scenario":"normal","actions":[{"id":"n1","type":"NoteAction"}],"flows":[]}`

	rrToken := doBatch4BReq(t, h, http.MethodPost, "/api/v1/workflow/simulate", "", apiToken, body)
	if rrToken.Code != http.StatusForbidden && rrToken.Code != http.StatusUnauthorized {
		t.Fatalf("API_TOKEN 调用 /workflow/simulate 必须返回 401/403，实际=%d body=%s", rrToken.Code, rrToken.Body.String())
	}

	rrJWT := doBatch4BReq(t, h, http.MethodPost, "/api/v1/workflow/simulate", adminJWT, "", body)
	if rrJWT.Code != http.StatusOK {
		t.Fatalf("交互式管理员 JWT 调用 /workflow/simulate 应返回 200，实际=%d body=%s", rrJWT.Code, rrJWT.Body.String())
	}
}

// TestBatch4B_R09_06_MCPWorkflowRunRespectsPausedAndPersistsState 验证 H20-R09-06：
// MCP workflow_run 统一走 ExecuteAndPersistWorkflow，拒绝暂停态 state='P'，并对活跃态工作流完整持久化 run_count/state/execution_state。
func TestBatch4B_R09_06_MCPWorkflowRunRespectsPausedAndPersistsState(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	_, database, _, _, engine, _, apiToken := newBatch4BAPITestServer(t, nil, &batch4BCountAction{calls: &calls})

	row := &db.WorkflowRow{
		Name:        "Batch4B MCP 工作流",
		TriggerType: "manual",
		State:       "P",
		Actions: []any{
			map[string]any{"id": "n1", "type": "Batch4BCountAction", "data": map[string]any{}},
		},
		Flows: []any{},
	}
	if _, err := database.CreateWorkflow(ctx, row); err != nil {
		t.Fatalf("create workflow: %v", err)
	}

	mcpAuth := mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: func() string { return apiToken },
		Superuser:        "admin",
	})
	mcpSrv := mcp.NewServer(mcpAuth, NewMCPBackend(Dependencies{
		DB:             database,
		WorkflowEngine: engine,
	}))

	callWorkflowRun := func(reqID int) (*httptest.ResponseRecorder, bool) {
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      reqID,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "workflow_run",
				"arguments": map[string]any{"id": row.ID, "from_begin": true},
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiToken)
		rr := httptest.NewRecorder()
		mcpSrv.ServeHTTP(rr, req)
		var env struct {
			Error  *struct{ Code int } `json:"error"`
			Result struct {
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &env)
		return rr, env.Error != nil || env.Result.IsError
	}

	// 1. 暂停态必须拒绝执行，Action 调用次数为 0
	rrPaused, isErrPaused := callWorkflowRun(1)
	if !isErrPaused {
		t.Fatalf("暂停态工作流经 MCP workflow_run 必须返回错误，实际=%s", rrPaused.Body.String())
	}
	if calls.Load() != 0 {
		t.Fatalf("暂停态工作流严禁被执行，实际 calls=%d", calls.Load())
	}

	// 2. 启动后经 MCP workflow_run 执行成功，且持久化 run_count=1、state=S、execution_state 非空
	if err := database.UpdateWorkflowStateOnly(ctx, row.ID, "W"); err != nil {
		t.Fatal(err)
	}
	rrActive, isErrActive := callWorkflowRun(2)
	if rrActive.Code != http.StatusOK || isErrActive {
		t.Fatalf("活跃工作流经 MCP workflow_run 应执行成功，实际 code=%d body=%s", rrActive.Code, rrActive.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("期望动作执行 1 次，实际=%d", calls.Load())
	}
	after, err := database.GetWorkflowByID(ctx, row.ID)
	if err != nil || after == nil {
		t.Fatalf("重新读取工作流失败: %v", err)
	}
	if after.RunCount != 1 || after.State != "S" || len(after.ExecutionState) == 0 {
		t.Fatalf("MCP 执行后必须持久化运行态，实际 run_count=%d state=%q execState=%v", after.RunCount, after.State, after.ExecutionState)
	}
}
