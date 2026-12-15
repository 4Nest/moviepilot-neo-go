package workflow

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestWorkflowEngineStructuredLogging(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	reg := NewRegistry()
	deps := &ActionDeps{Logger: logMgr.Logger(domain.ScopeWorkflow)}
	eng := NewEngine(reg, deps)

	ctx := logging.WithTraceID(context.Background(), "trace-wf-001")
	// 1. 正常执行成功工作流（未知节点前先测正常空流 / 延迟节点，再用未知节点测节点失败）
	wfOK := &Workflow{
		ID:   11,
		Name: "追新自动化",
		Actions: []Action{
			{ID: "n1", Type: "NoteAction", Name: "备注节点", Data: map[string]any{"content": "ok"}},
		},
	}
	resOK := eng.Execute(ctx, wfOK, true, nil)
	if !resOK.Success {
		t.Fatalf("工作流应成功: %+v", resOK)
	}

	// 2. 节点失败工作流
	wfFail := &Workflow{
		ID:   12,
		Name: "异常工作流",
		Actions: []Action{
			{ID: "bad1", Type: "NonExistentAction", Name: "坏节点"},
		},
	}
	resFail := eng.Execute(ctx, wfFail, true, nil)
	if resFail.Success {
		t.Fatal("未知动作节点的工作流应失败")
	}

	res, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeWorkflow, Limit: 20})
	var hasOKSummary, hasNodeWarn, hasFailErr bool
	for _, rec := range res.Items {
		if rec.TraceID != "trace-wf-001" {
			t.Fatalf("工作流日志未透传 trace_id: %q", rec.TraceID)
		}
		if rec.Level == "INFO" && strings.Contains(rec.Message, "工作流[追新自动化]执行完成") {
			hasOKSummary = true
		}
		if rec.Level == "WARN" && strings.Contains(rec.Message, "工作流[异常工作流]节点[坏节点]执行失败") {
			hasNodeWarn = true
		}
		if rec.Level == "ERROR" && strings.Contains(rec.Message, "工作流[异常工作流]执行失败") {
			hasFailErr = true
		}
	}
	if !hasOKSummary || !hasNodeWarn || !hasFailErr {
		t.Fatalf("workflow 日志覆盖不足: ok=%v nodeWarn=%v failErr=%v items=%+v", hasOKSummary, hasNodeWarn, hasFailErr, res.Items)
	}
}

type mockPassFailFilter struct{}

func (mockPassFailFilter) Evaluate(_ context.Context, _ string, _ *domain.ParsedMedia, tor *domain.TorrentInfo) (*domain.FilterDecision, error) {
	if strings.Contains(tor.Title, "KEEP") {
		return &domain.FilterDecision{Passed: true, EncodedPriority: 100}, nil
	}
	return &domain.FilterDecision{Passed: false, RejectReason: "规则淘汰"}, nil
}

func TestWorkflowNodeInfoSummaryAndConditionSkipLogging(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	reg := NewRegistry()
	deps := &ActionDeps{
		Logger:        logMgr.Logger(domain.ScopeWorkflow),
		TorrentFilter: mockPassFailFilter{},
	}
	eng := NewEngine(reg, deps)

	ctx := logging.WithTraceID(context.Background(), "trace-wf-002")
	ac := NewActionContext()
	ac.Torrents = []TorrentContext{
		{TorrentInfo: &domain.TorrentInfo{Title: "Movie.2025.KEEP.2160p"}},
		{TorrentInfo: &domain.TorrentInfo{Title: "Movie.2025.DROP.720p"}},
		{TorrentInfo: &domain.TorrentInfo{Title: "Movie.2025.DROP2.720p"}},
	}
	wf := &Workflow{
		ID:          21,
		Name:        "条件分支审计流",
		TriggerType: "manual",
		Context:     ac,
		Actions: []Action{
			{ID: "filter1", Type: "FilterTorrentsAction", Name: "过滤种子"},
			{ID: "note_skip", Type: "NoteAction", Name: "仅多条命中通知", Data: map[string]any{"content": "should skip"}},
		},
		Flows: []ActionFlow{
			{ID: "f1", Source: "filter1", Target: "note_skip", Condition: "last.torrents.count > 5"},
		},
	}
	// FromBegin=false 以保留初始预设 Context 中的 Torrents
	res := eng.Execute(ctx, wf, false, nil)
	if !res.Success {
		t.Fatalf("工作流应成功: %+v", res)
	}

	// 定时触发工作流：开始日志不应在 INFO 级别刷屏，但节点完成与结束汇总仍可见
	wfTimer := &Workflow{
		ID:          22,
		Name:        "定时巡检流",
		TriggerType: "timer",
		Timer:       "*/5 * * * *",
		Actions: []Action{
			{ID: "n1", Type: "NoteAction", Name: "定时备注", Data: map[string]any{"content": "ping"}},
		},
	}
	resTimer := eng.Execute(ctx, wfTimer, true, nil)
	if !resTimer.Success {
		t.Fatalf("定时工作流应成功: %+v", resTimer)
	}

	qRes, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeWorkflow, Limit: 50})
	var hasManualStart, hasTimerStartInfo, hasFilterNodeInfo, hasSkipNodeInfo bool
	for _, rec := range qRes.Items {
		if rec.Level == "INFO" && strings.Contains(rec.Message, "工作流[条件分支审计流]开始执行") && strings.Contains(rec.Message, "手动触发") {
			hasManualStart = true
		}
		if rec.Level == "INFO" && strings.Contains(rec.Message, "工作流[定时巡检流]开始执行") {
			hasTimerStartInfo = true
		}
		if rec.Level == "INFO" &&
			strings.Contains(rec.Message, "工作流[条件分支审计流] 节点[过滤种子]完成：过滤筛选：输入 3 → 保留 1 条") &&
			rec.Fields["node_id"] == "filter1" &&
			rec.Fields["action_type"] == "FilterTorrentsAction" {
			if _, ok := rec.Fields["span_ms"]; ok {
				hasFilterNodeInfo = true
			}
		}
		if rec.Level == "INFO" &&
			strings.Contains(rec.Message, "工作流[条件分支审计流] 节点[仅多条命中通知]跳过") &&
			strings.Contains(rec.Message, "last.torrents.count > 5") &&
			rec.Fields["node_id"] == "note_skip" &&
			rec.Fields["condition"] == "last.torrents.count > 5" {
			hasSkipNodeInfo = true
		}
	}
	if !hasManualStart || hasTimerStartInfo || !hasFilterNodeInfo || !hasSkipNodeInfo {
		t.Fatalf("工作流详细 INFO 日志不符合预期: manualStart=%v timerStartInfo=%v filterNode=%v skipNode=%v items=%+v",
			hasManualStart, hasTimerStartInfo, hasFilterNodeInfo, hasSkipNodeInfo, qRes.Items)
	}
}
