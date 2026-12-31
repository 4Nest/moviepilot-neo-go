package domain

import (
	"context"
	"strings"
	"time"
)

const (
	// CloudSlug115 是 115 云盘规范存储标识。
	CloudSlug115 = "u115"
	// CloudSlug139 是中国移动云盘规范存储标识。
	CloudSlug139 = "u139"
	// CloudSlugGuangya 是光鸭云盘规范存储标识。
	CloudSlugGuangya = "guangya"
	// CloudSlugGDrive 是 Google Drive 规范存储标识。
	CloudSlugGDrive = "gdrive"
)

// NormalizeCloudStorageSlug 将各类云盘别名统一规范化为唯一标准存储标识（u115 / u139 / guangya / gdrive / 其余保持小写）。
// 全仓唯一真源，L1~L4 统一复用，消除多处重复别名映射。
func NormalizeCloudStorageSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "115", "u115", "cloud115":
		return CloudSlug115
	case "139", "u139", "139yun", "cloud139", "mobile139":
		return CloudSlug139
	case "guangya", "guangyapan", "uguangya", "gyp", "gy":
		return CloudSlugGuangya
	case "gdrive", "googledrive", "google_drive", "google-drive", "google drive", "gd", "cloudgdrive", "谷歌云盘":
		return CloudSlugGDrive
	default:
		return s
	}
}

// IsCloudStorageSlug 判断给定存储标识是否为系统原生支持的云盘存储（u115 / u139 / guangya / gdrive）。
func IsCloudStorageSlug(raw string) bool {
	switch NormalizeCloudStorageSlug(raw) {
	case CloudSlug115, CloudSlug139, CloudSlugGuangya, CloudSlugGDrive:
		return true
	default:
		return false
	}
}

// CloudItem 是跨云盘统一的文件/目录元数据 DTO，供 L3/L4 统一编排使用。
type CloudItem struct {
	Storage     string    `json:"storage"`
	FileID      string    `json:"file_id"`
	ParentID    string    `json:"parent_id,omitempty"`
	PickCode    string    `json:"pick_code,omitempty"`
	Name        string    `json:"name"`
	Path        string    `json:"path"`
	Extension   string    `json:"extension,omitempty"`
	Size        int64     `json:"size"`
	SubtreeSize int64     `json:"subtree_size,omitempty"`
	IsDir       bool      `json:"is_dir"`
	ModifyTime  int64     `json:"modify_time,omitempty"`
	CreatedAt   time.Time `json:"created_at,omitempty"`
	SHA1        string    `json:"sha1,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
	MD5         string    `json:"md5,omitempty"`
	GCID        string    `json:"gcid,omitempty"`
}

// CloudQuota 是跨云盘统一的空间配额摘要 DTO。
type CloudQuota struct {
	Configured bool   `json:"configured"`
	Storage    string `json:"storage"`
	UserID     string `json:"user_id,omitempty"`
	UserName   string `json:"user_name,omitempty"`
	TotalBytes int64  `json:"total_bytes"`
	UsedBytes  int64  `json:"used_bytes"`
	FreeBytes  int64  `json:"free_bytes"`
}

// CloudChangeEvent 表示增量同步捕获到的单条云端文件或目录变更。
type CloudChangeEvent struct {
	Storage    string `json:"storage"`
	FileID     string `json:"file_id"`
	ParentID   string `json:"parent_id,omitempty"`
	PickCode   string `json:"pick_code,omitempty"`
	Name       string `json:"name"`
	Path       string `json:"path,omitempty"`
	Size       int64  `json:"size"`
	IsDir      bool   `json:"is_dir"`
	ModifyTime int64  `json:"modify_time"`
	Deleted    bool   `json:"deleted,omitempty"`
}

// CloudDriver 是 L0 统一云盘核心驱动接口，由 L2 各云盘客户端实现，L4 通过 CloudRegistry 统一调度。
type CloudDriver interface {
	CloudLinkResolver

	Slug() string
	HasAuth() bool
	QuotaSummary(ctx context.Context) (*CloudQuota, error)
	ListCloudDir(ctx context.Context, parentID, parentPath string) ([]CloudItem, error)
	GetCloudItem(ctx context.Context, cloudPath string) (*CloudItem, error)
	GetCloudItemStrict(ctx context.Context, cloudPath string) (*CloudItem, error)
	EnsureCloudFolder(ctx context.Context, cloudDir string) (*CloudItem, error)
	DeleteCloudIDs(ctx context.Context, fileIDs []string) error
	MoveCloudIDs(ctx context.Context, fileIDs []string, targetDirID string) error
}

// CloudDetailByIDer 是可选高阶能力接口：支持按 fileID O(1) 查询远端元数据（含最新路径与目录大小）。
// 实现该接口的驱动在 STRM 存在性核验、播放自愈、Move 后回查与目录体积统计时自动走 O(1) 高速通道。
type CloudDetailByIDer interface {
	GetCloudDetailByID(ctx context.Context, fileID string) (*CloudItem, error)
}

// CloudTreeExporter 是可选高阶能力接口：支持一次性全盘或子树高速导出（如 115 export_dir/show_dir=0、光鸭 parentId="*"）。
// 实现该接口的驱动自动接入 STRM GenerateModeDirectoryTree 模式。
type CloudTreeExporter interface {
	ExportCloudTree(ctx context.Context, rootID, rootPath string) ([]CloudItem, error)
}

// CloudIncrementalSyncer 是可选高阶能力接口：支持按时间戳游标低成本拉取云端增量变更。
type CloudIncrementalSyncer interface {
	PollCloudChanges(ctx context.Context, cursor int64) (changes []CloudChangeEvent, nextCursor int64, needFullResync bool, err error)
}
