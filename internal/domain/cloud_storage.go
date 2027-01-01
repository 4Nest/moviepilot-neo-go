package domain

import (
	"context"
	"errors"
	"io"
	"os"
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

// ErrCloudFileNotFound 表示云端目标文件或对象已永久不存在或已被删除的通用领域哨兵错误。
var ErrCloudFileNotFound = errors.New("cloud file not found")

type cloudNotFoundChecker interface {
	IsNotFound() bool
}

type cloudTimeoutChecker interface {
	Timeout() bool
}

// IsCloudFileNotFound 判断云盘直链或元数据解析错误是否明确属于「云端文件/对象不存在或已删除」的永久性失效。
// 严防误判：
//   - 任何超时、取消、网络抖动、429/限流/冷却/风控（含 911）、5xx、鉴权失效/未登录/未配置均返回 false；
//   - 对双通道或多子通道拼接错误（含 Unwrap() []error 或 " | " / "; webapi: " 拼接文本），
//     仅当全部有效子错误一致确认文件不存在时才返回 true；
//   - 严禁裸匹配 "404" 数字，防止 URL / pick_code / trace_id / 端口号中的 404 误伤。
func IsCloudFileNotFound(err error) bool {
	return isCloudFileNotFound(err, 0)
}

func isCloudFileNotFound(err error, depth int) bool {
	if err == nil || depth > 16 {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	var te cloudTimeoutChecker
	if errors.As(err, &te) && te.Timeout() {
		return false
	}

	// 多错误容器（如 115 双通道失败或 proapi+webapi 组合错误）：要求全部非空子错误均确认文件不存在。
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		subs := multi.Unwrap()
		hasSub := false
		for _, sub := range subs {
			if sub == nil {
				continue
			}
			hasSub = true
			if !isCloudFileNotFound(sub, depth+1) {
				return false
			}
		}
		if hasSub {
			return true
		}
	}

	if err == os.ErrNotExist || err == ErrCloudFileNotFound {
		return true
	}
	if nfc, ok := err.(cloudNotFoundChecker); ok && nfc.IsNotFound() {
		return true
	}

	if single, ok := err.(interface{ Unwrap() error }); ok {
		if inner := single.Unwrap(); inner != nil {
			if hasCloudNonNotFoundSignal(strings.ToLower(err.Error())) {
				return false
			}
			if isCloudFileNotFound(inner, depth+1) {
				return true
			}
			// 若内层包含多通道错误容器且未能一致确认不存在，严禁被外层文本模糊匹配绕过。
			if containsMultiUnwrapError(inner, depth+1) {
				return false
			}
		}
	}

	return isCloudNotFoundMessage(err.Error())
}

func containsMultiUnwrapError(err error, depth int) bool {
	if err == nil || depth > 16 {
		return false
	}
	if _, ok := err.(interface{ Unwrap() []error }); ok {
		return true
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return containsMultiUnwrapError(single.Unwrap(), depth+1)
	}
	return false
}

func isCloudNotFoundMessage(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	// 115 双通道拼接分隔符 " | " 以及 Cookie 双子通道分隔符 "; webapi: "：
	// 所有通道/子通道必须一致为明确文件不存在，任一通道为瞬时/限流/鉴权/未知错误即保守返回 false。
	channelSegs := strings.Split(trimmed, " | ")
	hasSeg := false
	for _, chSeg := range channelSegs {
		chSeg = strings.TrimSpace(chSeg)
		if chSeg == "" {
			continue
		}
		subSegs := splitWebAPISubSegments(chSeg)
		for _, sub := range subSegs {
			sub = strings.TrimSpace(sub)
			if sub == "" {
				continue
			}
			hasSeg = true
			if !isSingleCloudNotFoundMessage(sub) {
				return false
			}
		}
	}
	return hasSeg
}

func splitWebAPISubSegments(seg string) []string {
	idx := strings.Index(strings.ToLower(seg), "; webapi:")
	if idx < 0 {
		return []string{seg}
	}
	left := strings.TrimSpace(seg[:idx])
	right := strings.TrimSpace(seg[idx+len("; webapi:"):])
	var out []string
	if left != "" {
		out = append(out, left)
	}
	if right != "" {
		out = append(out, right)
	}
	return out
}

func isSingleCloudNotFoundMessage(raw string) bool {
	msg := strings.ToLower(strings.TrimSpace(raw))
	if msg == "" {
		return false
	}
	if hasCloudNonNotFoundSignal(msg) {
		return false
	}

	// 1. 明确云盘业务不存在错误码（115 OpenAPI: 430004/50003/990009；115 Cookie: 50015/70005；光鸭: 10004；通用: 404）
	for _, code := range []string{"430004", "50003", "990009", "50015", "70005", "10004", "404"} {
		if hasNamedCodeToken(msg, code) {
			return true
		}
	}

	// 2. 明确 HTTP 404 语义（严禁裸 "404" 匹配，规避 pick_code/URL/端口/trace_id 误判）
	for _, prefix := range []string{
		"http 404",
		"http/1.1 404",
		"http/2 404",
		"status 404",
		"status=404",
		"status: 404",
		"status:404",
		"status_code=404",
		"statuscode=404",
		"404 not found",
	} {
		if hasBoundedToken(msg, prefix) {
			return true
		}
	}

	// 3. 明确文件不存在 / 已删除文案
	for _, marker := range []string{
		"不存在",
		"已删除",
		"已被删除",
		"not found",
		"no such file",
		"no such key",
		"no such object",
		"file not exist",
		"does not exist",
		"doesn't exist",
		"has been deleted",
		"was deleted",
		"file deleted",
		"object deleted",
		"resource deleted",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func hasCloudNonNotFoundSignal(msg string) bool {
	if msg == "eof" || strings.HasSuffix(msg, ": eof") || strings.Contains(msg, "unexpected eof") {
		return true
	}
	nonNotFoundMarkers := []string{
		// 超时 / 取消 / 网络传输
		"deadline exceeded",
		"context canceled",
		"context cancelled",
		"timeout",
		"timed out",
		"超时",
		"connection reset",
		"connection refused",
		"broken pipe",
		"dial tcp",
		"no such host",
		"tls handshake",
		"连接失败",
		"网络波动",
		// 限流 / 冷却 / 风控（429 / CloudGuard / 911）
		"too many requests",
		"rate limit",
		"ratelimit",
		"quota exceeded",
		"quotaexceeded",
		"限流",
		"访问上限",
		"频控",
		"cloudguard",
		"cooldown",
		"cooling",
		"冷却",
		"风控",
		// 5xx 服务端异常
		"bad gateway",
		"service unavailable",
		"gateway timeout",
		"internal server error",
		"服务暂时不可用",
		// 鉴权 / 未登录 / 配置与通道缺失
		"unauthorized",
		"forbidden",
		"invalid_token",
		"autherror",
		"access_token",
		"未登录",
		"认证失效",
		"凭据已失效",
		"凭据过期",
		"凭据无效",
		"已过期",
		"无可用认证通道",
		"未配置",
		"未初始化",
		"cookie_only",
		"不支持的云盘存储类型",
		// 非云端文件对象的 "not found" / "不存在"
		"host not found",
		"server not found",
		"dns not found",
		"route not found",
		"endpoint not found",
		"handler not found",
		"command not found",
		"账号不存在",
		"用户不存在",
		"会话不存在",
		"通道不存在",
		"配置不存在",
		"驱动不存在",
		"存储不存在",
	}
	for _, m := range nonNotFoundMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	for _, code := range []string{"429", "401", "403", "500", "502", "503", "504", "911", "40140123", "40140124", "40140125", "40140126"} {
		if hasNamedCodeToken(msg, code) {
			return true
		}
	}
	for _, statusPrefix := range []string{
		"http 429", "status 429", "status=429", "status: 429", "status:429", "429 限流",
		"http 401", "status 401", "status=401", "status: 401", "status:401",
		"http 403", "status 403", "status=403", "status: 403", "status:403",
		"http 500", "status 500", "status=500", "status: 500", "status:500",
		"http 502", "status 502", "status=502", "status: 502", "status:502",
		"http 503", "status 503", "status=503", "status: 503", "status:503",
		"http 504", "status 504", "status=504", "status: 504", "status:504",
	} {
		if hasBoundedToken(msg, statusPrefix) {
			return true
		}
	}
	return false
}

// hasNamedCodeToken 精确匹配独立字段 "code=<val>" / "code: <val>" / "errno=<val>" / "errno: <val>"，
// 要求键名前非标识符字符（排除 pick_code=430004）且值后非数字（排除 code=4300041）。
func hasNamedCodeToken(msg, code string) bool {
	for _, key := range []string{"code", "errno"} {
		offset := 0
		for offset < len(msg) {
			idx := strings.Index(msg[offset:], key)
			if idx < 0 {
				break
			}
			pos := offset + idx
			offset = pos + len(key)
			if pos > 0 && isIdentChar(msg[pos-1]) {
				continue
			}
			rest := msg[pos+len(key):]
			if len(rest) == 0 || (rest[0] != '=' && rest[0] != ':') {
				continue
			}
			rest = strings.TrimLeft(rest[1:], " ")
			if !strings.HasPrefix(rest, code) {
				continue
			}
			after := rest[len(code):]
			if len(after) > 0 && isASCIIDigit(after[0]) {
				continue
			}
			return true
		}
	}
	return false
}

// hasBoundedToken 精确匹配带边界的 HTTP/状态词元（前非标识符字符，后非数字）。
func hasBoundedToken(msg, token string) bool {
	offset := 0
	for offset < len(msg) {
		idx := strings.Index(msg[offset:], token)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		offset = pos + len(token)
		if pos > 0 && isIdentChar(msg[pos-1]) {
			continue
		}
		end := pos + len(token)
		if end < len(msg) && isASCIIDigit(msg[end]) {
			continue
		}
		return true
	}
	return false
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}
