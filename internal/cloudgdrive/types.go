package cloudgdrive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	// StorageSlug 是 Google Drive 规范存储标识。
	StorageSlug = domain.CloudSlugGDrive

	// DefaultAPIBaseURL 是 Google Drive v3 API 官方基地址。
	DefaultAPIBaseURL = "https://www.googleapis.com"
	// DefaultUploadBaseURL 是 Google Drive v3 上传官方基地址。
	DefaultUploadBaseURL = "https://www.googleapis.com"
	// DefaultTokenURL 是 Google OAuth 2.0 令牌换取与刷新端点。
	DefaultTokenURL = "https://oauth2.googleapis.com/token"
	// DefaultAuthURL 是 Google OAuth 2.0 浏览器授权页基地址。
	DefaultAuthURL = "https://accounts.google.com/o/oauth2/v2/auth"
	// DefaultDriveScope 是 Google Drive 完整读写 OAuth 权限范围。
	DefaultDriveScope = "https://www.googleapis.com/auth/drive"

	// FolderMimeType 是 Google Drive 文件夹 MIME 类型。
	FolderMimeType = "application/vnd.google-apps.folder"
	// ShortcutMimeType 是 Google Drive 快捷方式 MIME 类型。
	ShortcutMimeType = "application/vnd.google-apps.shortcut"

	defaultAPIQPS         = 8.0
	defaultAPIBurst       = 4.0
	defaultUploadQPS      = 4.0
	defaultUploadBurst    = 2.0
	defaultDirCacheTTL    = 45 * time.Second
	defaultQuotaCacheTTL  = 60 * time.Second
	defaultLinkCacheTTL   = 45 * time.Minute
	defaultDirCacheMax    = 512
	defaultLinkCacheMax   = 2048
	defaultUploadChunkSz  = 16 * 1024 * 1024 // 16 MiB（严格 256 KiB 整数倍）
	defaultSessionMaxAge  = 156 * time.Hour  // 6.5 天（略小于 Google 7 天上限）
	defaultSACooldownDur  = 30 * time.Minute
	tokenRefreshLeadTime  = 120 * time.Second
)

var (
	// ErrNotConfigured 表示 Google Drive 尚未完成 OAuth2 或 Service Account 授权配置。
	ErrNotConfigured = errors.New("Google Drive 尚未配置或未授权")
	// ErrNotFound 表示目标云端路径或文件 ID 不存在（或已移入回收站）。
	ErrNotFound = errors.New("Google Drive 目标文件或目录不存在")
	// ErrAuthExpired 表示 OAuth2 Refresh Token 或 Service Account 凭据失效，需重新授权。
	ErrAuthExpired = errors.New("Google Drive 授权已失效，请重新授权或检查凭据")
	// ErrAllServiceAccountsExhausted 表示 SA 池中所有服务账号均处于配额/限流冷却状态。
	ErrAllServiceAccountsExhausted = errors.New("Google Drive 所有 Service Account 均已触发配额或频率限制，请稍后重试或补充 SA 密钥")
	// ErrFileExists 表示目标目录已存在同名文件且当前策略不允许覆盖。
	ErrFileExists = errors.New("Google Drive 目标目录已存在同名文件")
	// ErrNameConflictWithFile 表示创建目录时父目录已存在同名普通文件。
	ErrNameConflictWithFile = errors.New("Google Drive 同名普通文件冲突，无法创建目录")
	// ErrInvalidProxy 表示配置的代理地址无效（严格 Fail-Closed，绝不静默直连）。
	ErrInvalidProxy = errors.New("Google Drive 网络代理配置无效")
)

// AuthMode 定义 Google Drive 认证模式。
type AuthMode string

const (
	AuthModeOAuth2         AuthMode = "oauth2"
	AuthModeServiceAccount AuthMode = "service_account"
)

// ProxyMode 定义 Google Drive 访问 Google API 与流式代理的网络代理策略。
type ProxyMode string

const (
	ProxyModeInherit ProxyMode = "inherit" // 默认：跟随系统全局 PROXY_HOST
	ProxyModeCustom  ProxyMode = "custom"  // 使用 Google Drive 专属 ProxyURL
	ProxyModeDirect  ProxyMode = "direct"  // 强制直连（忽略全局代理）
)

// DeliveryMode 定义 Google Drive 播放交付模式。
type DeliveryMode string

const (
	DeliveryModeProxyStream DeliveryMode = "proxy_stream" // 默认：服务端零缓冲 Range 流式代理（绝不泄露 Token）
	DeliveryModeWorker302   DeliveryMode = "worker_302"   // 可选：外部受控 Cloudflare Worker / 签名网关 302
)

// ServiceAccountKey 描述单个 Google Cloud Service Account JSON 密钥的核心字段。
type ServiceAccountKey struct {
	Type         string `json:"type,omitempty"`
	ProjectID    string `json:"project_id,omitempty"`
	PrivateKeyID string `json:"private_key_id,omitempty"`
	PrivateKey   string `json:"private_key"`
	ClientEmail  string `json:"client_email"`
	ClientID     string `json:"client_id,omitempty"`
	TokenURI     string `json:"token_uri,omitempty"`
}

// Credential 描述持久化到 systemconfig("GoogleDriveCredentials") 的完整认证与路由配置。
type Credential struct {
	AuthMode           AuthMode            `json:"auth_mode"`
	ClientID           string              `json:"client_id,omitempty"`
	ClientSecret       string              `json:"client_secret,omitempty"`
	RefreshToken       string              `json:"refresh_token,omitempty"`
	AccessToken        string              `json:"access_token,omitempty"`
	TokenExpiry        int64               `json:"token_expiry,omitempty"` // Unix 秒
	ServiceAccounts    []ServiceAccountKey `json:"service_accounts,omitempty"`
	DriveID            string              `json:"drive_id,omitempty"`        // 空=个人盘 My Drive；非空=Shared Drive ID
	DriveName          string              `json:"drive_name,omitempty"`      // 展示用共享盘名称
	RootID             string              `json:"root_id,omitempty"`         // 可选子目录根 ID
	ResolveShortcuts   *bool               `json:"resolve_shortcuts,omitempty"` // nil 默认 true
	ProxyMode          ProxyMode           `json:"proxy_mode,omitempty"`
	ProxyURL           string              `json:"proxy_url,omitempty"`
	DeliveryMode       DeliveryMode        `json:"delivery_mode,omitempty"`
	WorkerURLTemplate  string              `json:"worker_url_template,omitempty"`
	WorkerSignSecret   string              `json:"worker_sign_secret,omitempty"`
	UserEmail          string              `json:"user_email,omitempty"`
	UserDisplayName    string              `json:"user_display_name,omitempty"`
	ChangesPageToken   string              `json:"changes_page_token,omitempty"`
	UpdatedAt          string              `json:"updated_at,omitempty"`
}

// ShouldResolveShortcuts 返回是否启用快捷方式透明解析（默认 true）。
func (c Credential) ShouldResolveShortcuts() bool {
	if c.ResolveShortcuts == nil {
		return true
	}
	return *c.ResolveShortcuts
}

// NormalizedAuthMode 返回规范化后的认证模式。
func (c Credential) NormalizedAuthMode() AuthMode {
	switch strings.ToLower(strings.TrimSpace(string(c.AuthMode))) {
	case string(AuthModeServiceAccount), "sa", "service-account":
		return AuthModeServiceAccount
	case string(AuthModeOAuth2), "oauth":
		return AuthModeOAuth2
	default:
		if len(c.ServiceAccounts) > 0 && strings.TrimSpace(c.RefreshToken) == "" {
			return AuthModeServiceAccount
		}
		return AuthModeOAuth2
	}
}

// NormalizedProxyMode 返回规范化后的代理策略（默认 inherit）。
func (c Credential) NormalizedProxyMode() ProxyMode {
	switch strings.ToLower(strings.TrimSpace(string(c.ProxyMode))) {
	case string(ProxyModeCustom):
		return ProxyModeCustom
	case string(ProxyModeDirect):
		return ProxyModeDirect
	default:
		return ProxyModeInherit
	}
}

// NormalizedDeliveryMode 返回规范化后的播放交付策略（默认 proxy_stream）。
func (c Credential) NormalizedDeliveryMode() DeliveryMode {
	switch strings.ToLower(strings.TrimSpace(string(c.DeliveryMode))) {
	case string(DeliveryModeWorker302):
		return DeliveryModeWorker302
	default:
		return DeliveryModeProxyStream
	}
}

// EffectiveRootID 返回当前配置的逻辑根目录 ID（优先 RootID，其次 DriveID，个人盘默认 "root"）。
func (c Credential) EffectiveRootID() string {
	if rid := strings.TrimSpace(c.RootID); rid != "" && rid != "/" && rid != "0" {
		return rid
	}
	if did := strings.TrimSpace(c.DriveID); did != "" {
		return did
	}
	return "root"
}

// HasAuth 判断当前凭据是否具备最小可用认证信息。
func (c Credential) HasAuth() bool {
	switch c.NormalizedAuthMode() {
	case AuthModeServiceAccount:
		for _, sa := range c.ServiceAccounts {
			if strings.TrimSpace(sa.ClientEmail) != "" && strings.TrimSpace(sa.PrivateKey) != "" {
				return true
			}
		}
		return false
	default:
		if strings.TrimSpace(c.ClientID) != "" && strings.TrimSpace(c.ClientSecret) != "" && strings.TrimSpace(c.RefreshToken) != "" {
			return true
		}
		return strings.TrimSpace(c.AccessToken) != ""
	}
}

// Clone 深拷贝 Credential，避免共享切片或指针引发数据竞争。
func (c Credential) Clone() Credential {
	cp := c
	if c.ResolveShortcuts != nil {
		v := *c.ResolveShortcuts
		cp.ResolveShortcuts = &v
	}
	if len(c.ServiceAccounts) > 0 {
		cp.ServiceAccounts = make([]ServiceAccountKey, len(c.ServiceAccounts))
		copy(cp.ServiceAccounts, c.ServiceAccounts)
	}
	return cp
}

// IdentityFingerprint 计算账号/作用域身份指纹（不含常规刷新易变的 access_token），用于切号与断点会话隔离。
func (c Credential) IdentityFingerprint() string {
	h := sha256.New()
	mode := c.NormalizedAuthMode()
	rt := strings.TrimSpace(c.RefreshToken)
	_, _ = fmt.Fprintf(h, "mode=%s|cid=%s|csec=%s|rt=%s|email=%s|drive=%s|root=%s|",
		mode,
		strings.TrimSpace(c.ClientID),
		strings.TrimSpace(c.ClientSecret),
		rt,
		strings.ToLower(strings.TrimSpace(c.UserEmail)),
		strings.TrimSpace(c.DriveID),
		c.EffectiveRootID(),
	)
	// 纯 AccessToken 场景（无 RefreshToken）必须纳入 AccessToken 指纹，确保换号必然递增 credGen
	if mode == AuthModeOAuth2 && rt == "" {
		_, _ = fmt.Fprintf(h, "at=%s|", strings.TrimSpace(c.AccessToken))
	}
	for _, sa := range c.ServiceAccounts {
		pkSum := sha256.Sum256([]byte(strings.TrimSpace(sa.PrivateKey)))
		_, _ = fmt.Fprintf(h, "sa=%s:%s:%x|",
			strings.ToLower(strings.TrimSpace(sa.ClientEmail)),
			strings.TrimSpace(sa.PrivateKeyID),
			pkSum[:8],
		)
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// MaskEmail 脱敏邮箱地址（保留首尾可读字符，严禁日志明文泄露完整隐私邮箱）。
func MaskEmail(email string) string {
	e := strings.TrimSpace(email)
	if e == "" {
		return ""
	}
	local, domainPart, ok := strings.Cut(e, "@")
	if !ok {
		if len(e) <= 4 {
			return "****"
		}
		return e[:2] + "****" + e[len(e)-2:]
	}
	if len(local) <= 2 {
		return local[:1] + "****@" + domainPart
	}
	return local[:2] + "****" + local[len(local)-1:] + "@" + domainPart
}

// Config 配置 Google Drive 客户端。
type Config struct {
	APIBaseURL          string
	UploadBaseURL       string
	TokenURL            string
	AllowAnyHost        bool // 仅用于本地 httptest 单测放行回环测试端点
	SessionDir          string
	APIQPS              float64 // <= 0 使用默认 8 QPS；< 0 关闭限流（单测用）
	UploadQPS           float64
	UploadChunkSize     int64         // <= 0 默认 16 MiB
	RetryBaseDelay      time.Duration // <= 0 默认 1s；用于 403 userRateLimitExceeded / 429 截断指数退避基准时长
	GlobalProxyProvider func(ctx context.Context) string
	OnTokenRefreshed    func(cred Credential)
	HTTPClient          *http.Client // 仅用于单测自定义注入；生产留空由动态代理 Transport 托管
	Clock               func() time.Time
}

// FileItem 是 Google Drive 标准化文件/目录条目。
type FileItem struct {
	FileID      string    `json:"file_id"`
	ParentID    string    `json:"parent_id,omitempty"`
	Name        string    `json:"name"`
	Path        string    `json:"path,omitempty"`
	MimeType    string    `json:"mime_type,omitempty"`
	IsDir       bool      `json:"is_dir"`
	Size        int64     `json:"size"`
	MD5         string    `json:"md5,omitempty"`
	SHA1        string    `json:"sha1,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
	ModifiedAt  time.Time `json:"modified_at,omitempty"`
	CreatedAt   time.Time `json:"created_at,omitempty"`
	Trashed       bool      `json:"trashed,omitempty"`
	IsShortcut    bool      `json:"is_shortcut,omitempty"`
	ShortcutID    string    `json:"shortcut_id,omitempty"`
	TargetFileID  string    `json:"target_file_id,omitempty"`
	TargetTrashed bool      `json:"target_trashed,omitempty"`
	OutOfRoot     bool      `json:"out_of_root,omitempty"`
	DriveID       string    `json:"drive_id,omitempty"`
}

// EffectiveContentID 返回读取文件字节流时应使用的真实内容对象 ID（快捷方式返回目标 ID，普通条目返回自身 ID）。
// 注意：删除、重命名、移动、覆写等所有写操作严禁调用本方法，必须直接作用于 FileID（条目自身节点 ID）。
func (f FileItem) EffectiveContentID() string {
	if f.IsShortcut && strings.TrimSpace(f.TargetFileID) != "" {
		return strings.TrimSpace(f.TargetFileID)
	}
	return strings.TrimSpace(f.FileID)
}

// SharedDrive 描述一个 Google Shared Drive（共享云端硬盘 / 团队盘）。
type SharedDrive struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// QuotaInfo 描述 Google Drive 账号与存储容量摘要。
type QuotaInfo struct {
	UserEmail       string `json:"user_email,omitempty"`
	UserDisplayName string `json:"user_display_name,omitempty"`
	TotalBytes      int64  `json:"total_bytes"` // 0 表示无限容量（如 Shared Drive 或企业无限版）
	UsedBytes       int64  `json:"used_bytes"`
	UsedInDrive     int64  `json:"used_in_drive"`
	UsedInTrash     int64  `json:"used_in_trash"`
	FreeBytes       int64  `json:"free_bytes"`
	Unlimited       bool   `json:"unlimited"`
}

// UploadOptions 控制本地文件上传到 Google Drive 的行为。
type UploadOptions struct {
	Overwrite  bool
	OnProgress func(uploaded, total int64)
}

// UploadResult 描述上传完成后的远端文件信息。
type UploadResult struct {
	FileID     string
	FileName   string
	CloudPath  string
	Size       int64
	MD5        string
	UpdatedInPlace bool // true 表示通过 PATCH 原地覆盖已有同名文件，保持原 FileID
	Resumed    bool     // true 表示通过 308 断点续传恢复上传
}

// APIError 封装 Google Drive HTTP/JSON 结构化错误，便于精确区分鉴权失效、配额轮换与 404。
type APIError struct {
	StatusCode int
	Reason     string
	Message    string
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Reason != "" {
		return fmt.Sprintf("Google Drive API 错误 (HTTP %d, %s): %s", e.StatusCode, e.Reason, e.Message)
	}
	return fmt.Sprintf("Google Drive API 错误 (HTTP %d): %s", e.StatusCode, e.Message)
}

// IsNotFound 判断是否为目标不存在错误。
func (e *APIError) IsNotFound() bool {
	return e != nil && (e.StatusCode == http.StatusNotFound || strings.EqualFold(e.Reason, "notFound"))
}

// IsAuthError 判断是否为 Token 失效/未授权错误。
func (e *APIError) IsAuthError() bool {
	return e != nil && (e.StatusCode == http.StatusUnauthorized || strings.EqualFold(e.Reason, "authError"))
}

// IsQuotaOrRateLimit 判断是否为可触发 AIMD 退避或 Service Account 池自动轮换的限流/配额错误。
func (e *APIError) IsQuotaOrRateLimit() bool {
	if e == nil {
		return false
	}
	if e.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if e.StatusCode != http.StatusForbidden {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(e.Reason)) {
	case "userratelimitexceeded", "ratelimitexceeded", "storagequotaexceeded",
		"downloadquotaexceeded", "dailylimitexceeded", "sharingratelimitexceeded",
		"teamdrivefilelimitexceeded", "quotaexceeded":
		return true
	default:
		msg := strings.ToLower(e.Message)
		return strings.Contains(msg, "quota") || strings.Contains(msg, "rate limit") || strings.Contains(msg, "limit exceeded")
	}
}

// IsTransientRateLimit 判断是否为 Google Drive 文档规定的可截断指数退避重试速率限流
// （HTTP 429 或 HTTP 403 userRateLimitExceeded / rateLimitExceeded / sharingRateLimitExceeded）。
// 与永久存储配额耗尽（storageQuotaExceeded）区分，避免在空间已满时盲目重试。
func (e *APIError) IsTransientRateLimit() bool {
	if e == nil {
		return false
	}
	if e.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if e.StatusCode != http.StatusForbidden {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(e.Reason)) {
	case "userratelimitexceeded", "ratelimitexceeded", "sharingratelimitexceeded":
		return true
	case "":
		return strings.Contains(strings.ToLower(e.Message), "rate limit")
	default:
		return false
	}
}

// IsRetryableServerError 判断是否为 5xx 临时上游错误。
func (e *APIError) IsRetryableServerError() bool {
	return e != nil && (e.StatusCode >= 500 || e.StatusCode == http.StatusTooManyRequests)
}
