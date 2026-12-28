package pluginsdk

import (
	"context"
	"net/http"
	"time"
)

// DefaultStorageMoveTimeout 为受控存储移动（可能涉及跨文件系统大文件流式复制与 SHA-256 校验）在调用方 ctx 未设置 Deadline 时的默认超时预算（30m）。
// 当调用方传入携带 Deadline 的 ctx 时，始终以 ctx 为准。
const DefaultStorageMoveTimeout = 30 * time.Minute

// 受控存储移动冲突策略、单条状态与移动方式常量。
const (
	StorageMoveConflictError = "error"
	StorageMoveConflictSkip  = "skip"

	StorageMoveStatusMoved           = "moved"
	StorageMoveStatusPlanned         = "planned"
	StorageMoveStatusSkipped         = "skipped"
	StorageMoveStatusConflict        = "conflict"
	StorageMoveStatusSourceRemaining = "source_remaining"
	StorageMoveStatusError           = "error"

	StorageMoveMethodRename     = "rename"
	StorageMoveMethodCopyDelete = "copy_delete"
	StorageMoveMethodDryRun     = "dry_run"
)

// StorageMoveItem 描述单次受控存储移动请求中的单个源文件或目录条目。
type StorageMoveItem struct {
	Path string `json:"path"`
	Name string `json:"name,omitempty"`
}

// StorageMoveRequest 请求宿主在已授权本地下载根目录与整理/监控目录根之间执行受控移动（需独立高危权限 storage:move）。
type StorageMoveRequest struct {
	Storage             string            `json:"storage,omitempty"`               // 首版仅支持空或 "local"
	Items               []StorageMoveItem `json:"items"`
	TargetPath          string            `json:"target_path"`
	SourceRoot          string            `json:"source_root,omitempty"`
	DryRun              bool              `json:"dry_run,omitempty"`
	OnConflict          string            `json:"on_conflict,omitempty"`           // error（默认）| skip
	CleanupEmptyParents bool              `json:"cleanup_empty_parents,omitempty"` // 默认 false；开启后在非 dry_run 移动成功后受控回收变空的源父目录链
	PreserveDirs        []string          `json:"preserve_dirs,omitempty"`         // 受保护目录列表（如保种根/任务 save_path），清理空父目录命中时立即停止且绝不删除
}

// StorageMoveItemResult 描述单个条目的受控移动执行或预演结果。
type StorageMoveItemResult struct {
	SourcePath       string   `json:"source_path"`
	TargetPath       string   `json:"target_path"`
	Status           string   `json:"status"`                       // moved | planned | skipped | conflict | source_remaining | error
	Method           string   `json:"method,omitempty"`             // rename | copy_delete | dry_run
	SourceRemaining  bool     `json:"source_remaining,omitempty"`
	Error            string   `json:"error,omitempty"`
	CleanedEmptyDirs int      `json:"cleaned_empty_dirs,omitempty"` // 本条目移动成功后回收的空源父目录数量
	CleanupWarnings  []string `json:"cleanup_warnings,omitempty"`   // 空源父目录清理阶段的脱敏告警（不影响 moved 状态）
}

// StorageMoveResponse 返回受控存储移动的逐项明细与汇总计数。
type StorageMoveResponse struct {
	Success              bool                    `json:"success"`
	Storage              string                  `json:"storage,omitempty"`
	DryRun               bool                    `json:"dry_run"`
	TargetPath           string                  `json:"target_path"`
	Items                []StorageMoveItemResult `json:"items"`
	Total                int                     `json:"total"`
	MovedCount           int                     `json:"moved_count"`
	PlannedCount         int                     `json:"planned_count"`
	SkippedCount         int                     `json:"skipped_count"`
	ConflictCount        int                     `json:"conflict_count"`
	SourceRemainingCount int                     `json:"source_remaining_count"`
	ErrorCount           int                     `json:"error_count"`
	CleanedEmptyDirs     int                     `json:"cleaned_empty_dirs,omitempty"` // 本次请求总计回收的空源父目录数量
	Message              string                  `json:"message,omitempty"`
}

func (c *HostClient) effectiveStorageMoveTimeout() time.Duration {
	budget := DefaultStorageMoveTimeout
	if base := c.effectiveLongOpTimeout(); base > budget {
		budget = base
	}
	return budget
}

// MoveStorage 请求宿主在已授权本地下载/整理/监控根目录之间受控移动文件或目录（需高危 storage:move 权限，能力标识 storage.move.v1）。
// 当 ctx 未设置 Deadline 时使用 DefaultStorageMoveTimeout（30m），避免跨盘大文件流式复制与 SHA-256 校验被默认短超时截断；
// 调用方传入带 Deadline 的 ctx 时始终以 ctx 为准。
func (c *HostClient) MoveStorage(ctx context.Context, req StorageMoveRequest) (*StorageMoveResponse, error) {
	var out StorageMoveResponse
	if err := c.doJSONWithTimeout(ctx, c.effectiveStorageMoveTimeout(), http.MethodPost, "/host/v1/storage/move", req, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []StorageMoveItemResult{}
	}
	return &out, nil
}
