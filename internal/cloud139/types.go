// Package cloud139 实现中国移动云盘（139云盘）L2 纯能力引擎：
// 支持新版个人云（personal_new）与旧版个人云（personal_old），
// 提供 Basic Authorization 校验与自动续期、Mcloud-Sign 请求签名、个人云路由探测、
// 配额查询、目录列举、直链解析（domain.CloudLinkResolver）、SHA256 秒传与分片上传、
// 创建目录、重命名、云端移动与移入回收站。
// 本包位于 L2，严禁导入任何其他 L2 兄弟包。
package cloud139

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// AccountMode 表示移动云盘个人云接口版本。
type AccountMode string

const (
	ModePersonalNew AccountMode = "personal_new" // 新版个人云（默认，支持浏览、直链、秒传/分片上传、改名、移动、回收站）
	ModePersonalOld AccountMode = "personal_old" // 旧版个人云（支持浏览、直链、建目录、改名、回收站）
)

const (
	DefaultStorageSlug = "u139"
	RootIDPersonalNew  = "/"
	RootIDPersonalOld  = "00019700101000000001"

	DefaultAuthRefreshURL = "https://aas.caiyun.feixin.10086.cn/tellin/authTokenRefresh.do"
	DefaultRoutePolicyURL = "https://user-njs.yun.139.com/user/route/qryRoutePolicy"
	DefaultQuotaURL       = "https://user-njs.yun.139.com/user/disk/quota/detail"
	DefaultLegacyBaseURL  = "https://yun.139.com"
)

var (
	ErrNotConfigured   = errors.New("cloud139: 移动云盘尚未配置 Authorization 凭据")
	ErrAuthInvalid     = errors.New("cloud139: 移动云盘 Authorization 格式错误，请粘贴 Basic 后的完整 Base64 凭据")
	ErrAuthExpired     = errors.New("cloud139: 移动云盘 Authorization 已过期，请重新从官网登录后导入")
	ErrNotFound        = errors.New("cloud139: 云端文件或目录不存在")
	ErrUnsupportedMode = errors.New("cloud139: 当前旧版个人云模式不支持该操作，请切换至新版个人云（personal_new）")
)

// CloudError 表示结构化的移动云盘接口错误。
type CloudError struct {
	Kind          string
	Code          string
	Retryable     bool
	WriteRejected bool
	RetryAfter    time.Duration
	Message       string
	Cause         error
}

func (e *CloudError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("cloud139 error (%s/%s)", e.Kind, e.Code)
}

func (e *CloudError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Credential 描述持久化及运行期持有的移动云盘凭据与路由状态。
type Credential struct {
	Authorization string      `json:"authorization"`
	Mode          AccountMode `json:"mode"`
	RootID        string      `json:"root_id,omitempty"`
	APIHost       string      `json:"api_host,omitempty"`
	Phone         string      `json:"phone,omitempty"`
	ExpiresAt     int64       `json:"expires_at,omitempty"` // Unix 毫秒时间戳
}

// Config 定义 cloud139.Client 初始化参数。
type Config struct {
	StorageSlug        string
	HTTPClient         *http.Client
	UploadHTTPClient   *http.Client
	Logger             *slog.Logger
	MinRequestInterval time.Duration
	OnCredentialUpdate func(Credential)

	// 以下字段供单元测试覆写上游地址，生产留空使用官方地址。
	AuthRefreshURL string
	RoutePolicyURL string
	QuotaURL       string
	LegacyBaseURL  string
	AllowAnyHost   bool
}

// FileItem 表示移动云盘中的单个文件或目录元数据。
type FileItem struct {
	Storage    string `json:"storage"`
	FileID     string `json:"fileid"`
	ParentID   string `json:"parent_id,omitempty"`
	Name       string `json:"name"`
	Path       string `json:"path"`
	Extension  string `json:"extension,omitempty"`
	Size       int64  `json:"size"`
	IsDir      bool   `json:"is_dir"`
	ModifyTime int64  `json:"modify_time"`
	SHA256     string `json:"sha256,omitempty"`
}

// QuotaInfo 汇总移动云盘账号状态与空间配额。
type QuotaInfo struct {
	Configured    bool        `json:"configured"`
	Mode          AccountMode `json:"mode"`
	Phone         string      `json:"phone,omitempty"`
	PhoneMasked   string      `json:"phone_masked,omitempty"`
	APIHost       string      `json:"api_host,omitempty"`
	ExpiresAt     int64       `json:"expires_at,omitempty"`
	ExpiresInDays int         `json:"expires_in_days,omitempty"`
	Total         int64       `json:"total"`
	Used          int64       `json:"used"`
	Available     int64       `json:"available"`
	TotalFormat   string      `json:"total_format,omitempty"`
	UsedFormat    string      `json:"used_format,omitempty"`
	RemainFormat  string      `json:"remain_format,omitempty"`
	RootID        string      `json:"root_id,omitempty"`
}

// UploadProgress 描述单文件哈希与分片上传的实时字节进度。
type UploadProgress struct {
	Stage            string  `json:"stage"` // hash | rapid | upload | complete
	UploadedBytes    int64   `json:"uploaded_bytes"`
	TotalBytes       int64   `json:"total_bytes"`
	Percent          float64 `json:"percent"`
	SpeedBytesPerSec int64   `json:"speed_bytes_per_sec"`
	ETASeconds       int64   `json:"eta_seconds"`
	PartNumber       int     `json:"part_number,omitempty"`
	TotalParts       int     `json:"total_parts,omitempty"`
}

// UploadOptions 控制移动云盘秒传探测与进度回调。
type UploadOptions struct {
	RapidOnly       bool
	OnProgressEvent func(UploadProgress)
}

// UploadResult 描述本地文件秒传或分片上传移动云盘的最终结果。
type UploadResult struct {
	Item       *FileItem
	FileSize   int64
	FileSHA256 string
	Rapid      bool
	NeedUpload bool
}

// NormalizeMode 规范化移动云盘模式，非法或空值默认回退至新版个人云 personal_new。
func NormalizeMode(raw string) AccountMode {
	switch raw {
	case string(ModePersonalOld), "139old", "old", "personal":
		return ModePersonalOld
	default:
		return ModePersonalNew
	}
}

// DefaultRootID 返回对应模式的默认根目录标识。
func DefaultRootID(mode AccountMode) string {
	if mode == ModePersonalOld {
		return RootIDPersonalOld
	}
	return RootIDPersonalNew
}
