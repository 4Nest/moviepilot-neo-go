// Package cloudguangya 实现光鸭云盘（GuangYaPan）L2 纯 Go 原生网关。
// 本包仅可依赖 internal/domain 与 Go 标准库，严禁反向导入 internal/cloud115、cloud139、strm、mediaproxy 等 L2 兄弟包。
package cloudguangya

import (
	"errors"
	"strings"
	"time"
)

const (
	// StorageSlug 是光鸭云盘在全系统的规范存储标识。
	StorageSlug = "guangya"

	// DefaultAccountBaseURL 光鸭账号认证域名（OAuth2 Device Flow 扫码 & Token 刷新）。
	DefaultAccountBaseURL = "https://account.guangyapan.com"
	// DefaultAPIBaseURL 光鸭网盘文件与离线业务接口域名。
	DefaultAPIBaseURL = "https://api.guangyapan.com"
	// DefaultClientID 光鸭网页端默认公开 ClientID（支持用户通过高级配置覆盖）。
	DefaultClientID = "aMe-8VSlkrbQXpUR"
	// DefaultUserAgent 模拟主流桌面浏览器 UA。
	DefaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/147.0.0.0 Safari/537.36"

	defaultPageSize            = 100
	defaultAPIRateInterval     = 500 * time.Millisecond
	defaultDirCacheTTL         = 60 * time.Second
	defaultIDIndexTTL          = 60 * time.Second
	defaultDirCacheMaxEntries  = 256
	defaultIDIndexMaxEntries   = 20000
	defaultLinkCacheTTL        = 20 * time.Minute
	defaultLinkCacheMaxEntries = 2048
	defaultQRLifetime          = 120 * time.Second
)

var (
	// ErrNotConfigured 表示未配置光鸭云盘有效凭据。
	ErrNotConfigured = errors.New("光鸭云盘未配置认证凭据，请先扫码登录或填写 Refresh Token")
	// ErrNotFound 表示云端路径或文件 ID 不存在。
	ErrNotFound = errors.New("光鸭云盘目标文件或目录不存在")
	// ErrAuthExpired 表示访问令牌与刷新令牌均已失效，需重新扫码授权。
	ErrAuthExpired = errors.New("光鸭云盘登录状态已过期，请重新扫码授权")
	// ErrRapidUploadMiss 表示仅秒传模式（rapid_guangya）下 MD5 与 GCID/CID 均未命中秒传。
	ErrRapidUploadMiss = errors.New("光鸭云盘秒传未命中（当前配置为仅秒传模式，已跳过上传）")
	// ErrRootProtected 表示禁止删除、移动或重命名根目录。
	ErrRootProtected = errors.New("禁止删除或移动光鸭云盘根目录")
)

// quotaDataDTO 兼容光鸭空间接口不同版本字段命名（totalSpaceSize/usedSpaceSize 与 storageTotal/storageUsed）。
type quotaDataDTO struct {
	TotalSpaceSize *int64 `json:"totalSpaceSize"`
	UsedSpaceSize  *int64 `json:"usedSpaceSize"`
	StorageTotal   *int64 `json:"storageTotal"`
	StorageUsed    *int64 `json:"storageUsed"`
}

func (q quotaDataDTO) resolve() (total, used int64, ok bool) {
	if q.TotalSpaceSize != nil && (*q.TotalSpaceSize > 0 || q.StorageTotal == nil) {
		total = *q.TotalSpaceSize
		ok = true
	} else if q.StorageTotal != nil {
		total = *q.StorageTotal
		ok = true
	}
	if q.UsedSpaceSize != nil && (*q.UsedSpaceSize > 0 || q.StorageUsed == nil) {
		used = *q.UsedSpaceSize
	} else if q.StorageUsed != nil {
		used = *q.StorageUsed
	}
	return total, used, ok
}

// fileListItemDTO 兼容光鸭文件列表不同版本目录标识（resType 与 isFolder/isDir）。
type fileListItemDTO struct {
	FileID   string `json:"fileId"`
	ParentID string `json:"parentId"`
	FileName string `json:"fileName"`
	FileSize int64  `json:"fileSize"`
	ResType  *int   `json:"resType"`
	IsFolder *bool  `json:"isFolder"`
	IsDir    *bool  `json:"isDir"`
	CTime    int64  `json:"ctime"`
	UTime    int64  `json:"utime"`
}

func (it fileListItemDTO) isDir() bool {
	if it.ResType != nil {
		return *it.ResType == 2
	}
	if it.IsFolder != nil {
		return *it.IsFolder
	}
	if it.IsDir != nil {
		return *it.IsDir
	}
	return false
}

// Credential 保存光鸭云盘持久化凭据与设备标识。
type Credential struct {
	AccessToken  string `json:"access_token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	DeviceID     string `json:"device_id,omitempty"`
	DeviceSign   string `json:"device_sign,omitempty"`
	RootPath     string `json:"root_path,omitempty"`
	RootID       string `json:"root_id,omitempty"`
	UserID       string `json:"user_id,omitempty"`
	UserName     string `json:"user_name,omitempty"`
	UpdatedAt    int64  `json:"updated_at,omitempty"`
}

// EffectiveClientID 返回生效的 ClientID（优先用户自定义，留空回退内置 Web 默认值）。
func (c Credential) EffectiveClientID() string {
	if s := strings.TrimSpace(c.ClientID); s != "" {
		return s
	}
	return DefaultClientID
}

// EffectiveDeviceSign 返回生效的 X-Device-Sign 请求头。
func (c Credential) EffectiveDeviceSign(did string) string {
	if s := strings.TrimSpace(c.DeviceSign); s != "" {
		return s
	}
	if did != "" {
		return "wdi10." + did
	}
	return ""
}

// HasAuth 判断凭据是否包含可用的 AccessToken 或 RefreshToken。
func (c Credential) HasAuth() bool {
	return strings.TrimSpace(c.AccessToken) != "" || strings.TrimSpace(c.RefreshToken) != ""
}

// FileItem 表示光鸭云盘中的单个文件或目录节点。
type FileItem struct {
	FileID     string    `json:"file_id"`
	ParentID   string    `json:"parent_id,omitempty"`
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	IsDir      bool      `json:"is_dir"`
	Size       int64     `json:"size"`
	ModifiedAt time.Time `json:"modified_at,omitempty"`
	CreatedAt  time.Time `json:"created_at,omitempty"`
}

// QuotaInfo 表示光鸭云盘空间容量与账号摘要。
type QuotaInfo struct {
	TotalBytes int64  `json:"total_bytes"`
	UsedBytes  int64  `json:"used_bytes"`
	FreeBytes  int64  `json:"free_bytes"`
	UserID     string `json:"user_id,omitempty"`
	UserName   string `json:"user_name,omitempty"`
}

// UploadOptions 控制本地文件上传至光鸭云盘的策略与进度回调。
type UploadOptions struct {
	RapidOnly  bool
	OnProgress func(uploaded, total int64)
}

// UploadResult 描述光鸭云盘上传或秒传完成后的远端文件信息。
type UploadResult struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	Size     int64  `json:"size"`
	MD5      string `json:"md5,omitempty"`
	GCID     string `json:"gcid,omitempty"`
	Rapid    bool   `json:"rapid"`
	RapidBy  string `json:"rapid_by,omitempty"` // md5 | gcid
}

// QRSession 描述一次 OAuth2 Device Flow 扫码授权会话。
type QRSession struct {
	LoginID   string `json:"login_id"`
	QRURL     string `json:"qr_url"`
	ExpiresIn int    `json:"expires_in"`
	Interval  int    `json:"interval"`
}

// QRPollResult 描述扫码轮询单次结果。
type QRPollResult struct {
	Status     string     `json:"status"` // waiting | confirmed | expired | cancelled | failed
	Message    string     `json:"message,omitempty"`
	ExpiresIn  int        `json:"expires_in,omitempty"`
	Interval   int        `json:"interval,omitempty"`
	UserID     string     `json:"user_id,omitempty"`
	UserName   string     `json:"user_name,omitempty"`
	Quota      *QuotaInfo `json:"quota,omitempty"`
}

// OfflineSubfile 描述离线链接解析出的 BT 子文件项。
type OfflineSubfile struct {
	FileName  string `json:"file_name"`
	FileIndex int    `json:"file_index"`
	FileSize  int64  `json:"file_size"`
}

// OfflineResolveResult 描述 /cloudcollection/v1/resolve_res 的解析摘要。
type OfflineResolveResult struct {
	URL        string           `json:"url"`
	ResType    int              `json:"res_type"`
	InfoHash   string           `json:"info_hash,omitempty"`
	FileName   string           `json:"file_name,omitempty"`
	FileSize   int64            `json:"file_size,omitempty"`
	Subfiles   []OfflineSubfile `json:"subfiles,omitempty"`
}

// OfflineTask 描述光鸭云添加离线任务记录。
type OfflineTask struct {
	TaskID     string `json:"task_id"`
	FileName   string `json:"file_name"`
	TotalSize  int64  `json:"total_size"`
	Status     int    `json:"status"`
	StatusText string `json:"status_text"`
	Progress   int    `json:"progress"`
	FileID     string `json:"file_id,omitempty"`
	IsDir      bool   `json:"is_dir,omitempty"`
	URL        string `json:"url,omitempty"`
	CreateTime int64  `json:"create_time,omitempty"`
}

// NormalizeStorageSlug 归一化光鸭云盘的各类别名。
func NormalizeStorageSlug(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "guangya", "guangyapan", "uguangya", "gyp", "gy":
		return StorageSlug
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// MaskUserID 对用户标识做脱敏以便安全展示在状态接口中。
func MaskUserID(uid string) string {
	s := strings.TrimSpace(uid)
	rs := []rune(s)
	if len(rs) <= 4 {
		return s
	}
	if len(rs) <= 8 {
		return string(rs[:2]) + "****" + string(rs[len(rs)-2:])
	}
	return string(rs[:3]) + "****" + string(rs[len(rs)-3:])
}
