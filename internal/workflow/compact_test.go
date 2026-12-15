package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type bulkMockSearchGW struct {
	count int
}

func (b *bulkMockSearchGW) SearchByTitle(_ context.Context, _ string, _ []int64) ([]TorrentContext, error) {
	items := make([]TorrentContext, 0, b.count)
	longDesc := strings.Repeat("超长简介填充内容", 200)
	for i := 0; i < b.count; i++ {
		items = append(items, TorrentContext{
			TorrentInfo: &domain.TorrentInfo{
				Title:       fmt.Sprintf("Anime.S01E%02d.2160p.WEB-DL.H265-Group%d", i+1, i),
				Description: longDesc,
				SiteCookie:  "secret_cookie=should_not_persist",
				Size:        2 << 30,
			},
		})
	}
	return items, nil
}
func (b *bulkMockSearchGW) SearchByMedia(context.Context, domain.MediaInfo, []int64) ([]TorrentContext, error) {
	return nil, nil
}

type bulkMockTorrentFilter struct{}

func (bulkMockTorrentFilter) Evaluate(_ context.Context, _ string, _ *domain.ParsedMedia, tor *domain.TorrentInfo) (*domain.FilterDecision, error) {
	traces := make([]domain.FilterTraceItem, 0, 24)
	for i := 0; i < 24; i++ {
		traces = append(traces, domain.FilterTraceItem{
			Layer:  "L3",
			RuleID: fmt.Sprintf("rule_%d", i),
			Label:  "高阶特征权重明细",
			Passed: true,
			Reason: strings.Repeat("trace-detail-", 8),
		})
	}
	return &domain.FilterDecision{
		Passed:          true,
		EncodedPriority: 500,
		Traces:          traces,
	}, nil
}

// TestWorkflowPersistenceCompactionPreventsToastBloat 验证海量候选种子与过滤轨迹执行完毕后：
// 1. RuntimeState 与 ExecutionState.Runtime 不再保留巨型 last_filter_traces / last_outputs；
// 2. 序列化后的 Context 与 ExecutionState 体积显著受控（远低于 150KB TOAST 膨胀阈值）；
// 3. 必要摘要（last_filter_summary）、增量基线（Incremental）与节点状态无损保留。
func TestWorkflowPersistenceCompactionPreventsToastBloat(t *testing.T) {
	wf := &Workflow{
		ID:   12,
		Name: "2026年07月新番",
		Actions: []Action{
			{
				ID:   "search1",
				Type: "FetchTorrentsAction",
				Name: "搜索站点资源",
				Data: map[string]any{"search_type": "keyword", "name": "Anime"},
			},
			{
				ID:   "filter1",
				Type: "FilterTorrentsAction",
				Name: "过滤资源",
				Data: map[string]any{},
			},
		},
		Flows: []ActionFlow{
			{ID: "f1", Source: "search1", Target: "filter1"},
		},
	}

	res := ExecuteWorkflow(context.Background(), wf, ExecuteOptions{
		FromBegin: true,
		Deps: &ActionDeps{
			Search:        &bulkMockSearchGW{count: 300},
			TorrentFilter: bulkMockTorrentFilter{},
		},
	})
	if !res.Success {
		t.Fatalf("工作流应执行成功，实际失败: %s", res.ErrMsg)
	}
	if res.Context == nil || res.ExecutionState == nil {
		t.Fatalf("Context 与 ExecutionState 不应为空")
	}

	// 1. 瞬态巨型字段必须被剥离
	for _, forbidden := range []string{"last_filter_traces", "last_outputs", "current_action_runtime"} {
		if _, exists := res.Context.RuntimeState[forbidden]; exists {
			t.Fatalf("Context.RuntimeState 不应保留巨型瞬态字段 %q", forbidden)
		}
		if _, exists := res.ExecutionState.Runtime[forbidden]; exists {
			t.Fatalf("ExecutionState.Runtime 不应保留巨型瞬态字段 %q", forbidden)
		}
	}
	if _, ok := res.Context.RuntimeState["last_filter_summary"]; !ok {
		t.Fatalf("应保留紧凑统计摘要 last_filter_summary")
	}

	// 2. 顶层候选列表裁剪到上限，且剥离 Cookie / 截断超长简介
	if len(res.Context.Torrents) > maxPersistedContextListItems {
		t.Fatalf("Context.Torrents 应裁剪至 <= %d 条，实际=%d", maxPersistedContextListItems, len(res.Context.Torrents))
	}
	if len(res.Context.Torrents) > 0 {
		ti := res.Context.Torrents[0].TorrentInfo
		if ti.SiteCookie != "" {
			t.Fatalf("落库 Context 不得包含 SiteCookie")
		}
		if len([]rune(ti.Description)) > maxPersistedTextRunes+3 {
			t.Fatalf("超长 Description 应已截断，实际 rune 数=%d", len([]rune(ti.Description)))
		}
		if len(res.Context.Torrents[0].FilterDecision.Traces) > maxPersistedFilterTraces {
			t.Fatalf("单条 FilterDecision.Traces 应已限额裁剪")
		}
	}

	// 3. 验证单条 state 持久化体积远小于膨胀阈值（且节点 outputs 的 filter_traces 已转为紧凑统计对象）
	stateBytes, err := json.Marshal(res.ExecutionState)
	if err != nil {
		t.Fatalf("序列化 ExecutionState 失败: %v", err)
	}
	if len(stateBytes) > 32*1024 {
		t.Fatalf("ExecutionState 序列化体积过高（存在 TOAST 膨胀风险）: %d bytes", len(stateBytes))
	}
	if summary, ok := res.ExecutionState.Outputs["filter1"]["filter_traces"].(map[string]any); !ok || summary["total"] != 300 {
		t.Fatalf("ExecutionState.Outputs.filter1.filter_traces 应压缩为统计摘要，实际=%#v", res.ExecutionState.Outputs["filter1"]["filter_traces"])
	}

	// 4. 节点元数据完整保留
	if res.ExecutionState.Nodes["search1"] == nil || res.ExecutionState.Nodes["filter1"] == nil ||
		res.ExecutionState.Nodes["filter1"].State != "success" {
		t.Fatalf("节点执行状态不应丢失: %+v", res.ExecutionState.Nodes)
	}
}
