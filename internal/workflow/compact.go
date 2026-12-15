package workflow

import (
	"encoding/json"
	"strings"
)

const (
	// maxPersistedExecuteHistory 单次落库最多保留的动作执行历史条数。
	maxPersistedExecuteHistory = 64
	// maxPersistedHistoryMsgRunes 单条执行历史摘要最大字符数。
	maxPersistedHistoryMsgRunes = 512
	// maxPersistedContextListItems 顶层临时列表（候选种子/媒体/文件等）落库上限，防止百千条数据撑爆 PG TOAST。
	maxPersistedContextListItems = 100
	// maxPersistedOutputListItems 单节点输出/Artifacts/RuntimeState 中数组最大保留项数。
	maxPersistedOutputListItems = 64
	// maxPersistedFilterTraces 单个种子 FilterDecision.Traces 最大保留条数。
	maxPersistedFilterTraces = 16
	// maxPersistedTextRunes 单个描述/简介字段落库最大字符数。
	maxPersistedTextRunes = 512
	// maxPersistedMapEntryBytes RuntimeState / WorkflowContext / NodeOutputs 单键序列化体积上限（8KB）。
	maxPersistedMapEntryBytes = 8192
)

// CompactContextForPersistence 落库前原地裁剪 ActionContext 中的超大临时字段，
// 防止大批量搜索/过滤结果（如 last_filter_traces、海量候选列表与超长文本）把单条 context 撑爆至 150KB+ 导致 PG TOAST 膨胀；
// 同时完整保留执行历史、进度、必要运行态控制键与正常执行上下文。
func CompactContextForPersistence(ac *ActionContext) {
	if ac == nil {
		return
	}

	if len(ac.Content) > maxPersistedMapEntryBytes {
		ac.Content = truncateRunes(ac.Content, 2048)
	}

	if len(ac.ExecuteHistory) > maxPersistedExecuteHistory {
		ac.ExecuteHistory = append([]ActionExecution(nil), ac.ExecuteHistory[len(ac.ExecuteHistory)-maxPersistedExecuteHistory:]...)
	}
	for i := range ac.ExecuteHistory {
		ac.ExecuteHistory[i].Message = truncateRunes(ac.ExecuteHistory[i].Message, maxPersistedHistoryMsgRunes)
	}

	if len(ac.Torrents) > maxPersistedContextListItems {
		ac.Torrents = append([]TorrentContext(nil), ac.Torrents[:maxPersistedContextListItems]...)
	}
	for i := range ac.Torrents {
		if ti := ac.Torrents[i].TorrentInfo; ti != nil {
			ti.SiteCookie = ""
			ti.Description = truncateRunes(ti.Description, maxPersistedTextRunes)
		}
		if mi := ac.Torrents[i].MediaInfo; mi != nil {
			mi.Overview = truncateRunes(mi.Overview, maxPersistedTextRunes)
		}
		if fd := ac.Torrents[i].FilterDecision; fd != nil && len(fd.Traces) > maxPersistedFilterTraces {
			fd.Traces = append(fd.Traces[:0:0], fd.Traces[:maxPersistedFilterTraces]...)
		}
	}

	if len(ac.Medias) > maxPersistedContextListItems {
		ac.Medias = append(ac.Medias[:0:0], ac.Medias[:maxPersistedContextListItems]...)
	}
	for i := range ac.Medias {
		ac.Medias[i].Overview = truncateRunes(ac.Medias[i].Overview, maxPersistedTextRunes)
	}

	if len(ac.FileItems) > maxPersistedContextListItems {
		ac.FileItems = append([]FileItem(nil), ac.FileItems[:maxPersistedContextListItems]...)
	}
	if len(ac.Downloads) > maxPersistedContextListItems {
		ac.Downloads = append([]DownloadTask(nil), ac.Downloads[:maxPersistedContextListItems]...)
	}
	if len(ac.Sites) > maxPersistedContextListItems {
		ac.Sites = append([]SiteItem(nil), ac.Sites[:maxPersistedContextListItems]...)
	}
	if len(ac.Subscribes) > maxPersistedContextListItems {
		ac.Subscribes = append([]SubscribeItem(nil), ac.Subscribes[:maxPersistedContextListItems]...)
	}

	if len(ac.RuntimeState) > 0 {
		compactRuntimeStateMap(ac.RuntimeState)
	}
	if len(ac.WorkflowContext) > 0 {
		compactGenericMap(ac.WorkflowContext, true)
	}
	if len(ac.NodeOutputs) > 0 {
		compactNodeOutputsMap(ac.NodeOutputs)
	}
	if len(ac.Artifacts) > 0 {
		// Artifacts 为顶层列表镜像，剔除与顶层重复的大体积列表副本以防双倍落库
		for k := range artifactFields {
			delete(ac.Artifacts, k)
		}
		compactGenericMap(ac.Artifacts, false)
	}
}

// CompactExecutionStateForPersistence 落库前原地裁剪 ExecutionState 中的瞬态大对象，
// 完整保留 Nodes、Errors、Incremental 去重水位线与 ActionCache 滚动缓存。
func CompactExecutionStateForPersistence(st *ExecutionState) {
	if st == nil {
		return
	}
	if len(st.Runtime) > 0 {
		compactRuntimeStateMap(st.Runtime)
	}
	if len(st.Outputs) > 0 {
		compactNodeOutputsMap(st.Outputs)
	}
}

func compactRuntimeStateMap(m map[string]any) {
	delete(m, "last_filter_traces")
	delete(m, "last_outputs")
	delete(m, "current_action_runtime")
	compactGenericMap(m, true)
}

func compactNodeOutputsMap(outputs map[string]map[string]any) {
	for nodeID, out := range outputs {
		if len(out) == 0 {
			continue
		}
		if rawTraces, ok := out["filter_traces"]; ok {
			out["filter_traces"] = summarizeFilterTraces(rawTraces)
		}
		compactGenericMap(out, false)
		outputs[nodeID] = out
	}
}

func compactGenericMap(m map[string]any, keepControlKeys bool) {
	for k, v := range m {
		if keepControlKeys && isEssentialWorkflowControlKey(k) {
			continue
		}
		if v == nil {
			continue
		}
		switch typed := v.(type) {
		case string:
			if len(typed) > maxPersistedMapEntryBytes {
				m[k] = truncateRunes(typed, 2048)
			}
			continue
		case []any:
			if len(typed) > maxPersistedOutputListItems {
				typed = typed[:maxPersistedOutputListItems]
				m[k] = typed
			}
		case []TorrentFilterTraceRecord:
			m[k] = summarizeFilterTraces(typed)
			continue
		}
		if encoded, err := json.Marshal(m[k]); err == nil && len(encoded) > maxPersistedMapEntryBytes {
			m[k] = compactOversizedValue(m[k], len(encoded))
		}
	}
}

func compactOversizedValue(v any, origBytes int) any {
	switch typed := v.(type) {
	case []any:
		return map[string]any{
			"_truncated": true,
			"count":      len(typed),
			"bytes":      origBytes,
		}
	case []TorrentContext:
		return map[string]any{
			"_truncated": true,
			"count":      len(typed),
			"bytes":      origBytes,
		}
	default:
		return map[string]any{
			"_truncated": true,
			"bytes":      origBytes,
		}
	}
}

func summarizeFilterTraces(raw any) map[string]any {
	total, passed, rejected := 0, 0, 0
	switch list := raw.(type) {
	case []TorrentFilterTraceRecord:
		total = len(list)
		for _, item := range list {
			if item.Passed {
				passed++
			} else {
				rejected++
			}
		}
	case []any:
		total = len(list)
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				if p, _ := m["passed"].(bool); p {
					passed++
				} else {
					rejected++
				}
			}
		}
	}
	return map[string]any{
		"total":    total,
		"passed":   passed,
		"rejected": rejected,
	}
}

func isEssentialWorkflowControlKey(key string) bool {
	switch strings.TrimSpace(key) {
	case "node_states", "attempts", "errors", "progress", "finished_actions", "running_tasks", "last_filter_summary", "event_type":
		return true
	default:
		return false
	}
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "..."
}
