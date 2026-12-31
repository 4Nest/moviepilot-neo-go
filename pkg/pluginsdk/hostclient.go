package pluginsdk

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrForbidden 表示宿主拒绝了未声明或未获用户授权的能力调用。
var ErrForbidden = errors.New("宿主拒绝访问：插件未声明所需权限、尚未获用户授权或令牌无效")

// ErrPolicyBlocked 表示请求因宿主安全策略（如 SSRF 防护、同域校验或目标地址限制）被拒绝，而非插件权限或令牌问题。
var ErrPolicyBlocked = errors.New("宿主安全策略拒绝访问")

// hostPolicyBlockedError 在展示清晰安全策略拒绝文案的同时，兼容 errors.Is(..., ErrPolicyBlocked)、errors.Is(..., ErrForbidden) 与 IsHostStatus。
type hostPolicyBlockedError struct {
	status *hostStatusError
}

func (e *hostPolicyBlockedError) Error() string {
	if e.status != nil && e.status.message != "" {
		return fmt.Sprintf("%s: %s", ErrPolicyBlocked.Error(), e.status.message)
	}
	return ErrPolicyBlocked.Error()
}

func (e *hostPolicyBlockedError) Unwrap() []error {
	if e.status == nil {
		return []error{ErrPolicyBlocked, ErrForbidden}
	}
	return []error{ErrPolicyBlocked, ErrForbidden, e.status}
}

// hostForbiddenError 在保留 ErrForbidden 语义的同时携带底层 HTTP 状态码（401/403），供 IsHostStatus 精确识别。
type hostForbiddenError struct {
	status *hostStatusError
}

func (e *hostForbiddenError) Error() string {
	if e.status != nil && e.status.message != "" {
		return fmt.Sprintf("%s: %s", ErrForbidden.Error(), e.status.message)
	}
	return ErrForbidden.Error()
}

func (e *hostForbiddenError) Unwrap() []error {
	if e.status == nil {
		return []error{ErrForbidden}
	}
	return []error{ErrForbidden, e.status}
}

func formatHostForbiddenError(resp *http.Response, rawResp []byte) error {
	detail := strings.TrimSpace(string(rawResp))
	var apiErr APIResponse
	if json.Unmarshal(rawResp, &apiErr) == nil && strings.TrimSpace(apiErr.Message) != "" {
		detail = strings.TrimSpace(apiErr.Message)
	}
	statusCode := http.StatusForbidden
	reason := ""
	if resp != nil {
		if resp.StatusCode > 0 {
			statusCode = resp.StatusCode
		}
		reason = strings.ToLower(strings.TrimSpace(resp.Header.Get(HeaderHostRejectReason)))
	}
	stErr := &hostStatusError{statusCode: statusCode, message: detail}
	if statusCode == http.StatusForbidden && (reason == HostRejectReasonPolicy || reason == "ssrf") {
		return &hostPolicyBlockedError{status: stErr}
	}
	return &hostForbiddenError{status: stErr}
}

// DefaultMaxHostResponseBytes 为单次宿主 JSON 响应体的默认读取上限（24 MiB）。
const DefaultMaxHostResponseBytes int64 = 24 << 20

// DefaultHostClientTimeout 为常规宿主能力桥 RPC 的默认超时（35s），仅在调用方 ctx 未设置 Deadline 时生效。
const DefaultHostClientTimeout = 35 * time.Second

// DefaultLongOperationTimeout 为下载器快照采集、转种、加种、批量控制等已知长耗时宿主能力桥 RPC 的默认超时（3m），
// 仅在调用方 ctx 未设置 Deadline 时生效；调用方传入带 Deadline 的 ctx 时始终以 ctx 为准。
const DefaultLongOperationTimeout = 3 * time.Minute

const (
	// hostRequestTimeoutMargin 为携带宿主侧超时预算的代理抓取 RPC 在无 ctx Deadline 时预留的流控与通信余量（10s），
	// 避免宿主在自身超时上限内完成响应前被 SDK 客户端提前截断。
	hostRequestTimeoutMargin = 10 * time.Second

	// 以下常量与宿主侧代理抓取端点的超时契约对齐（internal/pluginhost/sitefetch*.go、internal/api/plugin_capabilities.go）。
	siteFetchHostMaxTimeout        = 30 * time.Second
	siteFetchTorrentHostMaxTimeout = 60 * time.Second
	netFetchHostDefaultTimeout     = 18 * time.Second
	netFetchHostMaxTimeout         = 30 * time.Second
	rssFetchHostDefaultTimeout     = 60 * time.Second
	rssFetchHostMaxTimeout         = 240 * time.Second
)

const (
	defaultTransferSafetyPageLimit    = 2000
	defaultTransferSafetyPageMaxBytes = 4 << 20
	maxTransferSafetyPages            = 10000
)

// ErrResponseTooLarge 表示响应体超过安全读取上限（包括宿主侧代理响应体上限拒绝如 net/fetch 8 MiB 上限，以及客户端单次 JSON 读取上限）。
var ErrResponseTooLarge = errors.New("宿主响应体超过单次读取上限")

// IsResponseTooLarge 判断错误是否表示响应体超过安全读取上限（等价于 errors.Is(err, ErrResponseTooLarge)）。
func IsResponseTooLarge(err error) bool {
	return errors.Is(err, ErrResponseTooLarge)
}

// ErrUnsupportedCapability 表示较老版本宿主尚未实现对应能力探测或桥接端点（如未注册端点 HTTP 404，或 HTTP 405/501）。
var ErrUnsupportedCapability = errors.New("当前宿主版本不支持该能力端点")

// IsUnsupportedCapability 判断错误是否表示当前宿主不支持目标能力端点（等价于 errors.Is(err, ErrUnsupportedCapability)）。
func IsUnsupportedCapability(err error) bool {
	return errors.Is(err, ErrUnsupportedCapability)
}

// ErrRateLimited 表示宿主能力桥因站点访问频率流控或上游 HTTP 429 冷却拒绝了本次请求。
var ErrRateLimited = errors.New("宿主站点访问频率流控已触发")

// ErrConfigConflict 表示插件配置条件写入（If-Match / X-Config-Revision）因版本过期或无效被宿主以 HTTP 412 拒绝。
var ErrConfigConflict = errors.New("插件配置版本冲突，请重新读取最新配置后再保存")

// ConfigConflictError 表示宿主返回 HTTP 412 Precondition Failed 时的结构化配置版本冲突错误，
// 携带服务端返回的最新修订版本号（CurrentRevision）与 ETag（CurrentETag）。
// 支持 errors.Is(err, ErrConfigConflict)、IsConfigConflict(err)、IsHostStatus(err, http.StatusPreconditionFailed) 与 errors.As。
type ConfigConflictError struct {
	StatusCode      int
	CurrentRevision string
	CurrentETag     string
	Message         string
	status          *hostStatusError
}

func (e *ConfigConflictError) Error() string {
	if e == nil {
		return ErrConfigConflict.Error()
	}
	if e.status != nil {
		return e.status.Error()
	}
	if strings.TrimSpace(e.Message) != "" {
		return fmt.Sprintf("宿主返回错误 (%d): %s", e.StatusCode, strings.TrimSpace(e.Message))
	}
	return ErrConfigConflict.Error()
}

func (e *ConfigConflictError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if e.status == nil {
		return []error{ErrConfigConflict}
	}
	return []error{ErrConfigConflict, e.status}
}

// IsConfigConflict 判断错误是否表示插件配置 CAS 版本冲突（等价于 errors.Is(err, ErrConfigConflict)）。
func IsConfigConflict(err error) bool {
	return errors.Is(err, ErrConfigConflict)
}

// HostRateLimitError 表示宿主能力桥返回 HTTP 429 限流错误，携带状态码、结构化错误码与解析后的建议重试时长 RetryAfter。
// 支持 errors.Is(err, ErrRateLimited)、IsRateLimited(err)、IsHostStatus(err, http.StatusTooManyRequests) 与 errors.As。
type HostRateLimitError struct {
	StatusCode int
	Code       string
	Message    string
	RetryAfter time.Duration
	status     *hostStatusError
}

func (e *HostRateLimitError) Error() string {
	if e == nil {
		return ErrRateLimited.Error()
	}
	if e.status != nil {
		return e.status.Error()
	}
	if strings.TrimSpace(e.Message) != "" {
		return fmt.Sprintf("宿主返回错误 (%d): %s", e.StatusCode, strings.TrimSpace(e.Message))
	}
	return ErrRateLimited.Error()
}

func (e *HostRateLimitError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if e.status == nil {
		return []error{ErrRateLimited}
	}
	return []error{ErrRateLimited, e.status}
}

// IsRateLimited 判断错误是否表示宿主返回了 HTTP 429 限流拒绝（等价于 errors.Is(err, ErrRateLimited)）。
func IsRateLimited(err error) bool {
	return errors.Is(err, ErrRateLimited)
}

// RateLimitRetryAfter 从宿主 429 限流错误链中提取建议等待时长（优先 JSON retry_after，回退 HTTP Retry-After 头）。
// 若错误不属于限流错误或未携带有效等待时长，返回 0。
func RateLimitRetryAfter(err error) time.Duration {
	if err == nil {
		return 0
	}
	var rlErr *HostRateLimitError
	if errors.As(err, &rlErr) && rlErr != nil && rlErr.RetryAfter > 0 {
		return rlErr.RetryAfter
	}
	return 0
}

// IsHostStatus 判断错误链中是否包含宿主返回的指定 HTTP 状态码之一。
// 当 err 为 nil 或未提供任何 codes 时返回 false。
func IsHostStatus(err error, codes ...int) bool {
	if err == nil || len(codes) == 0 {
		return false
	}
	var stErr *hostStatusError
	if !errors.As(err, &stErr) {
		return false
	}
	for _, code := range codes {
		if stErr.statusCode == code {
			return true
		}
	}
	return false
}

type hostStatusError struct {
	statusCode int
	message    string
}

func (e *hostStatusError) Error() string {
	return fmt.Sprintf("宿主返回错误 (%d): %s", e.statusCode, e.message)
}

// HostClient 封装插件通过 Unix Domain Socket + Scoped Token 访问宿主 /host/v1/* 受权能力的客户端。
// 插件进程严禁直接连接 SQLite / PostgreSQL，必须经由本客户端调用受权 API。
//
// 超时契约：
//   - 当调用方传入的 ctx 带有显式 Deadline 时，请求完全由 ctx Deadline 控制（可缩短亦可延长，不受默认预算截断）；
//     手动/交互调用方如需按场景收紧或放宽单次调用超时，应显式传入带 Deadline 的 ctx；
//   - 当调用方传入的 ctx 未设置 Deadline 时，常规 RPC 受 DefaultHostClientTimeout（默认 35s，可通过 SetTimeout 调整）保护；
//     长耗时下载器操作（ListDownloaders、TransferTorrent、AddTorrent、ControlTorrents）受 DefaultLongOperationTimeout（默认 3m）保护；
//     携带宿主侧超时预算的代理抓取 RPC（FetchSiteTorrent、SiteFetch、NetFetch、FetchRSSFeed）按请求 TimeoutSeconds/TimeoutSec
//     与宿主超时上限对齐并预留 10s 流控/通信余量（其中 FetchSiteTorrent 未传 TimeoutSeconds 时默认保底 70s 覆盖宿主 60s 上限）；
//     若通过 SetTimeout 设置了更大的默认超时，上述长耗时与代理抓取预算均同步取较大值而不会被截短；
//   - 客户端超时错误保留底层 error chain，调用方可通过 errors.Is(err, context.DeadlineExceeded) 及 net.Error 的 Timeout()
//     可靠识别客户端超时，并与宿主返回的结构化业务错误区分；
//   - 客户端超时仅表示插件侧停止等待响应，不代表宿主侧已发往下载器的操作必然中止或回滚；涉及跨下载器转种或入种等写操作时，
//     调用方应在超时后回查目标状态或按幂等逻辑收敛。
type HostClient struct {
	socketPath          string
	token               string
	transport           *http.Transport
	httpClient          *http.Client
	streamClient        *http.Client // 无整请求 Timeout 的共享连接池客户端：供流式读取与按 ctx deadline 控制的 RPC 复用
	maxResponseBytes    int64        // 可选单次 JSON 响应上限覆盖（<=0 时使用 DefaultMaxHostResponseBytes）
	defaultTimeoutNs    atomic.Int64 // 可选常规 RPC 默认超时覆盖（<=0 时使用 DefaultHostClientTimeout）
	longOpTimeoutNs     atomic.Int64 // 包内测试覆盖长耗时默认超时用（<=0 时使用 DefaultLongOperationTimeout）
	proxyFetchTimeoutNs atomic.Int64 // 包内测试覆盖代理抓取默认超时用（<=0 时按宿主超时上限与请求预算自动计算）
	capMu               sync.RWMutex // 保护宿主静态特性探测缓存（仅缓存成功探测的 Features，不缓存动态授权）
	hostFeaturesLoaded  bool
	hostFeatures        []string
}

// NewHostClient 构造基于 Unix Domain Socket 的受权宿主客户端。
func NewHostClient(socketPath, token string) *HostClient {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     60 * time.Second,
	}
	return &HostClient{
		socketPath: socketPath,
		token:      token,
		transport:  transport,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   DefaultHostClientTimeout,
		},
		streamClient: &http.Client{
			Transport: transport,
			Timeout:   0,
		},
	}
}

// SetTimeout 设置常规宿主 RPC 在调用方 ctx 未指定 Deadline 时的默认超时；传入 <=0 时恢复 DefaultHostClientTimeout（35s）。
// 当调用方传入的 ctx 已携带 Deadline 时，始终以 ctx 的 Deadline 为准（支持缩短或延长）。
func (c *HostClient) SetTimeout(timeout time.Duration) {
	if c == nil {
		return
	}
	if timeout <= 0 {
		c.defaultTimeoutNs.Store(0)
		return
	}
	c.defaultTimeoutNs.Store(int64(timeout))
}

func (c *HostClient) effectiveTimeout() time.Duration {
	if c != nil {
		if ns := c.defaultTimeoutNs.Load(); ns > 0 {
			return time.Duration(ns)
		}
	}
	return DefaultHostClientTimeout
}

func (c *HostClient) effectiveLongOpTimeout() time.Duration {
	longDefault := DefaultLongOperationTimeout
	if c != nil {
		if ns := c.longOpTimeoutNs.Load(); ns > 0 {
			longDefault = time.Duration(ns)
		}
	}
	if base := c.effectiveTimeout(); base > longDefault {
		return base
	}
	return longDefault
}

func (c *HostClient) effectiveProxyFetchTimeout(requestedSec int, defaultHostBudget, maxHostBudget time.Duration) time.Duration {
	if c != nil {
		if ns := c.proxyFetchTimeoutNs.Load(); ns > 0 {
			return time.Duration(ns)
		}
	}
	base := c.effectiveTimeout()
	hostBudget := defaultHostBudget
	if requestedSec > 0 {
		if maxHostBudget > 0 && int64(requestedSec) >= int64(maxHostBudget/time.Second) {
			hostBudget = maxHostBudget
		} else {
			hostBudget = time.Duration(requestedSec) * time.Second
		}
	}
	if maxHostBudget > 0 && hostBudget > maxHostBudget {
		hostBudget = maxHostBudget
	}
	if hostBudget <= 0 {
		return base
	}
	needed := hostBudget + hostRequestTimeoutMargin
	if needed > base {
		return needed
	}
	return base
}

func (c *HostClient) noTimeoutClient() *http.Client {
	if c == nil {
		return nil
	}
	if c.streamClient != nil {
		return c.streamClient
	}
	if c.transport != nil {
		return &http.Client{Transport: c.transport, Timeout: 0}
	}
	return c.httpClient
}

func (c *HostClient) requestClientAndContext(ctx context.Context, fallbackTimeout time.Duration) (*http.Client, context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	cli := c.noTimeoutClient()
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return cli, ctx, func() {}
	}
	if fallbackTimeout <= 0 {
		fallbackTimeout = c.effectiveTimeout()
	}
	reqCtx, cancel := context.WithTimeout(ctx, fallbackTimeout)
	return cli, reqCtx, cancel
}

// SetMaxResponseBytes 设置单次 JSON 响应体的读取上限（字节）；传入 <=0 时恢复默认 24 MiB。
func (c *HostClient) SetMaxResponseBytes(limit int64) {
	if c == nil {
		return
	}
	c.maxResponseBytes = limit
}

func (c *HostClient) responseByteLimit() int64 {
	if c != nil && c.maxResponseBytes > 0 {
		return c.maxResponseBytes
	}
	return DefaultMaxHostResponseBytes
}

func (c *HostClient) doJSON(ctx context.Context, method, path string, reqBody any, respOut any) error {
	return c.doJSONWithHeaders(ctx, method, path, nil, reqBody, respOut)
}

func (c *HostClient) doJSONWithTimeout(ctx context.Context, fallbackTimeout time.Duration, method, path string, reqBody any, respOut any) error {
	cli, reqCtx, cancel := c.requestClientAndContext(ctx, fallbackTimeout)
	defer cancel()
	return c.doJSONWithClient(reqCtx, cli, method, path, nil, reqBody, respOut)
}

func (c *HostClient) doJSONLong(ctx context.Context, method, path string, reqBody any, respOut any) error {
	return c.doJSONWithTimeout(ctx, c.effectiveLongOpTimeout(), method, path, reqBody, respOut)
}

func (c *HostClient) doJSONWithHeaders(ctx context.Context, method, path string, headers map[string]string, reqBody any, respOut any) error {
	_, err := c.doJSONWithHeadersAndResponse(ctx, method, path, headers, reqBody, respOut)
	return err
}

func (c *HostClient) doJSONWithHeadersAndResponse(ctx context.Context, method, path string, headers map[string]string, reqBody any, respOut any) (http.Header, error) {
	cli, reqCtx, cancel := c.requestClientAndContext(ctx, c.effectiveTimeout())
	defer cancel()
	return c.doJSONWithClientAndResponse(reqCtx, cli, method, path, headers, reqBody, respOut)
}

func (c *HostClient) doJSONWithClient(ctx context.Context, cli *http.Client, method, path string, headers map[string]string, reqBody any, respOut any) error {
	_, err := c.doJSONWithClientAndResponse(ctx, cli, method, path, headers, reqBody, respOut)
	return err
}

func (c *HostClient) doJSONWithClientAndResponse(ctx context.Context, cli *http.Client, method, path string, headers map[string]string, reqBody any, respOut any) (http.Header, error) {
	if c == nil || c.socketPath == "" {
		return nil, errors.New("宿主客户端未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if cli == nil || cli == c.httpClient {
		var cancel context.CancelFunc
		cli, ctx, cancel = c.requestClientAndContext(ctx, c.effectiveTimeout())
		defer cancel()
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("编码请求体失败: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://plugin-host"+path, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderPluginToken, c.token)
	req.Header.Set(HeaderMPPluginToken, c.token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("调用宿主 %s %s 失败: %w", method, path, err)
	}
	defer resp.Body.Close()

	respHeaders := resp.Header.Clone()
	limit := c.responseByteLimit()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return respHeaders, fmt.Errorf("读取宿主响应失败: %w", err)
	}
	if int64(len(rawResp)) > limit {
		return respHeaders, fmt.Errorf("%w: %s %s 响应体超过上限 %d 字节", ErrResponseTooLarge, method, path, limit)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return respHeaders, formatHostForbiddenError(resp, rawResp)
	}
	if resp.StatusCode >= 400 {
		return respHeaders, formatHostStatusError(method, path, resp, rawResp)
	}
	if respOut == nil || len(rawResp) == 0 {
		return respHeaders, nil
	}
	if err := json.Unmarshal(rawResp, respOut); err != nil {
		return respHeaders, fmt.Errorf("解码宿主响应 %s 失败: %w", path, err)
	}
	return respHeaders, nil
}

// ---------------- KV（强制绑定插件自身 storage_namespace） ----------------

// KVGet 读取自身 plugindata 命名空间下指定 key 的值并反序列化到 dst；不存在返回 found=false。
func (c *HostClient) KVGet(ctx context.Context, key string, dst any) (bool, error) {
	var raw struct {
		Found bool            `json:"found"`
		Value json.RawMessage `json:"value"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/kv/"+url.PathEscape(key), nil, &raw); err != nil {
		return false, err
	}
	if !raw.Found || len(raw.Value) == 0 || string(raw.Value) == "null" {
		return raw.Found, nil
	}
	if dst != nil {
		if err := json.Unmarshal(raw.Value, dst); err != nil {
			return true, fmt.Errorf("反序列化 KV(%s) 失败: %w", key, err)
		}
	}
	return true, nil
}

// KVSet 写入自身 plugindata 命名空间下的键值。
func (c *HostClient) KVSet(ctx context.Context, key string, value any) error {
	return c.doJSON(ctx, http.MethodPut, "/host/v1/kv/"+url.PathEscape(key), map[string]any{"value": value}, nil)
}

// KVDelete 删除自身 plugindata 命名空间下的指定 key。
func (c *HostClient) KVDelete(ctx context.Context, key string) error {
	return c.doJSON(ctx, http.MethodDelete, "/host/v1/kv/"+url.PathEscape(key), nil, nil)
}

// ---------------- 插件自身配置 ----------------

func extractConfigRevisionFromHeaders(h http.Header) (revision string, etag string) {
	if h == nil {
		return "", ""
	}
	etag = strings.TrimSpace(h.Get(HeaderETag))
	revision = strings.TrimSpace(h.Get(HeaderConfigRevision))
	if revision == "" {
		revision = etag
	}
	return revision, etag
}

// ConfigGet 读取宿主保存的插件配置字典。
func (c *HostClient) ConfigGet(ctx context.Context) (map[string]any, error) {
	cfg, _, err := c.ConfigGetWithRevision(ctx)
	return cfg, err
}

// ConfigGetWithRevision 读取宿主保存的插件配置字典以及当前配置修订版本（优先 X-Config-Revision，缺省回退 ETag）。
// 返回的 revision 可直接传入 ConfigSaveIfMatch 执行乐观并发控制（CAS）。
func (c *HostClient) ConfigGetWithRevision(ctx context.Context) (map[string]any, string, error) {
	var out map[string]any
	respHeaders, err := c.doJSONWithHeadersAndResponse(ctx, http.MethodGet, "/host/v1/config", nil, nil, &out)
	if err != nil {
		return nil, "", err
	}
	if out == nil {
		out = map[string]any{}
	}
	rev, _ := extractConfigRevisionFromHeaders(respHeaders)
	return out, rev, nil
}

// ConfigSave 保存插件配置到宿主持久化存储（无条件覆盖，保持向后兼容）。
func (c *HostClient) ConfigSave(ctx context.Context, cfg map[string]any) error {
	return c.doJSON(ctx, http.MethodPut, "/host/v1/config", cfg, nil)
}

// ConfigSaveIfMatch 基于 If-Match 条件头执行插件配置乐观锁保存（CAS）：
//   - ifMatch 不能为空（空白直接返回参数错误，绝不静默退化为无条件覆盖）；支持传入 ConfigGetWithRevision 返回的 revision 或 ETag；
//   - 保存成功返回推进后的最新 revision；
//   - 若配置已被其他路径更新或条件非法，宿主返回 HTTP 412，本方法返回 *ConfigConflictError（满足 errors.Is(err, ErrConfigConflict) 且携带服务端当前 revision/ETag）。
func (c *HostClient) ConfigSaveIfMatch(ctx context.Context, cfg map[string]any, ifMatch string) (string, error) {
	cond := strings.TrimSpace(ifMatch)
	if cond == "" {
		return "", errors.New("ifMatch 不能为空，请先调用 ConfigGetWithRevision 获取最新修订版本")
	}
	respHeaders, err := c.doJSONWithHeadersAndResponse(ctx, http.MethodPut, "/host/v1/config", map[string]string{
		HeaderIfMatch: cond,
	}, cfg, nil)
	if err != nil {
		return "", err
	}
	newRev, _ := extractConfigRevisionFromHeaders(respHeaders)
	return newRev, nil
}

// ---------------- 下载器受权能力 ----------------

// ListDownloaders 采集所有 qBittorrent / Transmission 下载器快照。
// 宿主按下载器串行采集状态与 tracker 信息，在多下载器或慢驱动场景下易超过常规 35s 预算；
// 当 ctx 未设置 Deadline 时使用 DefaultLongOperationTimeout（3m，若 SetTimeout 更大则取较大值）；
// 手动/交互调用方如需自定义收紧或放宽，请显式传入带 Deadline 的 ctx。
func (c *HostClient) ListDownloaders(ctx context.Context) ([]DownloaderSnapshot, error) {
	var out struct {
		Downloaders []DownloaderSnapshot `json:"downloaders"`
	}
	if err := c.doJSONLong(ctx, http.MethodGet, "/host/v1/downloaders", nil, &out); err != nil {
		return nil, err
	}
	return out.Downloaders, nil
}

// ListDownloaderFiles 读取指定下载器种子的文件清单（仅 qBittorrent 支持，需 downloader:read）。
// 返回的只有索引、相对路径与大小，供刷流容量预演等场景做路径独占/硬链接核对。
func (c *HostClient) ListDownloaderFiles(ctx context.Context, downloader, hash string) (*DownloaderFilesResponse, error) {
	var out DownloaderFilesResponse
	req := DownloaderFilesRequest{
		Downloader: strings.TrimSpace(downloader),
		Hash:       strings.TrimSpace(hash),
	}
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/downloaders/files", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// requireHostFeature 探测宿主是否宣告指定静态能力特性，并在单次成功探测后于客户端生命周期内复用结果；
// 探测失败（网络错误/5xx/不支持端点）时不缓存，并 fail-closed 返回错误，避免向旧宿主发出会触发危险默认行为的请求。
func (c *HostClient) requireHostFeature(ctx context.Context, feature, actionDesc string) error {
	if c != nil {
		c.capMu.RLock()
		loaded := c.hostFeaturesLoaded
		has := containsFeature(c.hostFeatures, feature)
		c.capMu.RUnlock()
		if loaded {
			if !has {
				return fmt.Errorf("%w: 宿主不支持 %s，已放弃%s", ErrUnsupportedCapability, feature, actionDesc)
			}
			return nil
		}
	}
	caps, err := c.GetHostCapabilities(ctx)
	if err != nil {
		return fmt.Errorf("探测宿主%s能力失败，已放弃%s: %w", actionDesc, actionDesc, err)
	}
	if c != nil {
		c.capMu.Lock()
		c.hostFeatures = append([]string(nil), caps.Features...)
		c.hostFeaturesLoaded = true
		c.capMu.Unlock()
	}
	if !caps.HasFeature(feature) {
		return fmt.Errorf("%w: 宿主不支持 %s，已放弃%s", ErrUnsupportedCapability, feature, actionDesc)
	}
	return nil
}

// DeleteTorrent 请求宿主删除指定下载器的指定种子。
//
// 当 req.AddedOn 非 nil 时，会先探测宿主是否支持 HostFeatureDownloaderDeleteGuard：旧宿主会静默忽略未知的 added_on 字段
// 并退化为 hash-only 删除，因此不支持时直接返回包装 ErrUnsupportedCapability 的错误且不发出删除请求（fail-closed）。
// 代际不匹配不视为错误，返回 deleted=false 与具体原因。
func (c *HostClient) DeleteTorrent(ctx context.Context, req DeleteTorrentRequest) (bool, string, error) {
	if req.AddedOn != nil {
		if err := c.requireHostFeature(ctx, HostFeatureDownloaderDeleteGuard, "删种代际校验"); err != nil {
			return false, "", err
		}
	}
	var out DeleteTorrentResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/downloaders/delete", req, &out); err != nil {
		return false, "", err
	}
	return out.Deleted, out.Message, nil
}

// ControlTorrents 请求宿主对指定下载器的种子批量执行 start/stop/recheck/reannounce 操作（需 downloader:write）。
// 当 ctx 未设置 Deadline 时使用 DefaultLongOperationTimeout（3m）；传入带 Deadline 的 ctx 时以 ctx 为准。
// 注意：若返回客户端超时（errors.Is(err, context.DeadlineExceeded)），宿主侧下载器操作仍可能在后台继续完成。
func (c *HostClient) ControlTorrents(ctx context.Context, req ControlTorrentsRequest) (*ControlTorrentsResponse, error) {
	var out ControlTorrentsResponse
	if err := c.doJSONLong(ctx, http.MethodPost, "/host/v1/downloaders/control", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetTorrentTags 请求宿主批量更新指定种子的标签与/或分类（需 downloader:write）。
func (c *HostClient) SetTorrentTags(ctx context.Context, req SetTorrentTagsRequest) (*SetTorrentTagsResponse, error) {
	var out SetTorrentTagsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/downloaders/tags", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListDownloaderTags 查询指定下载器的全部标签定义清册（仅 qBittorrent 支持，需 downloader:read）。
// 对不支持该能力的下载器（如 Transmission / rTorrent）或旧版本宿主，返回包装 ErrUnsupportedCapability 的错误。
func (c *HostClient) ListDownloaderTags(ctx context.Context, downloader string) (*ListDownloaderTagsResponse, error) {
	q := url.Values{}
	if dl := strings.TrimSpace(downloader); dl != "" {
		q.Set("downloader", dl)
	}
	path := "/host/v1/downloaders/tags/list"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out ListDownloaderTagsResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteDownloaderTags 删除指定下载器的标签定义（仅 qBittorrent 支持，需 downloader:write）。
// 当 req.UnusedOnly 为 true 时，宿主会先核验当前种子占用集合并跳过仍在使用的标签，返回实际删除与跳过清单。
// 对不支持该能力的下载器（如 Transmission / rTorrent）或旧版本宿主，返回包装 ErrUnsupportedCapability 的错误。
func (c *HostClient) DeleteDownloaderTags(ctx context.Context, req DeleteDownloaderTagsRequest) (*DeleteDownloaderTagsResponse, error) {
	var out DeleteDownloaderTagsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/downloaders/tags/delete", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SyncDownloaderChanges 基于隔离游标增量拉取指定下载器的种子删除与变更摘要（仅 qBittorrent 支持，需 downloader:read）。
// 返回结果经宿主严格白名单投影，仅包含 next_cursor、full_update、removed_hashes、updated_hashes 与 truncated。
// 对不支持该能力的下载器（如 Transmission / rTorrent）或旧版本宿主，返回包装 ErrUnsupportedCapability 的错误。
func (c *HostClient) SyncDownloaderChanges(ctx context.Context, req SyncDownloaderChangesRequest) (*SyncDownloaderChangesResponse, error) {
	q := url.Values{}
	if dl := strings.TrimSpace(req.Downloader); dl != "" {
		q.Set("downloader", dl)
	}
	q.Set("cursor", strconv.FormatInt(req.Cursor, 10))
	if req.Limit != 0 {
		q.Set("limit", strconv.Itoa(req.Limit))
	}
	path := "/host/v1/downloaders/changes?" + q.Encode()
	var out SyncDownloaderChangesResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AddTorrent 请求宿主向指定下载器添加种子（torrent_base64 / magnet / url 三选一，需 downloader:write）。
// 当 ctx 未设置 Deadline 时使用 DefaultLongOperationTimeout（3m）；传入带 Deadline 的 ctx 时以 ctx 为准。
// 注意：若返回客户端超时（errors.Is(err, context.DeadlineExceeded)），宿主侧加种仍可能在后台成功，调用方应通过下载器状态确认。
func (c *HostClient) AddTorrent(ctx context.Context, req AddTorrentRequest) (*AddTorrentResponse, error) {
	// SkipSystemTags 会让种子脱离自动整理与死种巡检，必须对旧宿主 Fail-Closed，
	// 避免旧宿主静默忽略该字段后误打 TORRENT_TAG。
	if req.SkipSystemTags {
		if err := c.requireHostFeature(ctx, HostFeatureDownloaderAddSkipSystemTags, "加种跳过系统标签"); err != nil {
			return nil, err
		}
	}
	var out AddTorrentResponse
	if err := c.doJSONLong(ctx, http.MethodPost, "/host/v1/downloaders/add", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TransferTorrent 请求宿主在进程内部将源下载器种子安全转种至目标下载器（原始 .torrent 绝不出宿主，需 downloader:write）。
// 当 ctx 未设置 Deadline 时使用 DefaultLongOperationTimeout（3m）；传入带 Deadline 的 ctx 时以 ctx 为准。
// 注意：若返回客户端超时（errors.Is(err, context.DeadlineExceeded)），宿主侧转种仍可能在后台继续完成，调用方应回查目标下载器状态避免重复处理或误判失败。
func (c *HostClient) TransferTorrent(ctx context.Context, req TransferTorrentRequest) (*TransferTorrentResponse, error) {
	var out TransferTorrentResponse
	if err := c.doJSONLong(ctx, http.MethodPost, "/host/v1/downloaders/transfer", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- 整理与上云安全锁 / 游标历史 ----------------

// ListTransferSafetyItems 通过宿主一致快照分页接口完整拉取已整理且已上云安全记录列表。
// 任一分页请求失败、响应超限或快照/总数不一致时 fail-closed 返回错误，绝不返回部分残缺列表。
func (c *HostClient) ListTransferSafetyItems(ctx context.Context) ([]TransferSafetyItem, error) {
	pageBytes := int64(defaultTransferSafetyPageMaxBytes)
	if respLimit := c.responseByteLimit(); respLimit/2 < pageBytes {
		pageBytes = respLimit / 2
		if pageBytes < 1024 {
			pageBytes = 1024
		}
	}

	var (
		all           []TransferSafetyItem
		snapshotID    string
		cursor        = "0"
		expectedTotal = -1
	)
	for pageNum := 0; pageNum < maxTransferSafetyPages; pageNum++ {
		page, err := c.ListTransferSafetyPage(ctx, snapshotID, cursor, defaultTransferSafetyPageLimit, pageBytes)
		if err != nil {
			return nil, err
		}
		if page == nil {
			return nil, errors.New("宿主返回空安全索引分页响应")
		}
		if pageNum == 0 {
			snapshotID = strings.TrimSpace(page.SnapshotID)
			if page.Total > 0 {
				expectedTotal = page.Total
			}
		} else if snapshotID != "" && strings.TrimSpace(page.SnapshotID) != "" && strings.TrimSpace(page.SnapshotID) != snapshotID {
			return nil, fmt.Errorf("安全索引分页快照不一致: 期望 %q, 实际 %q", snapshotID, page.SnapshotID)
		}

		if len(page.Items) > 0 {
			if all == nil && expectedTotal > 0 {
				all = make([]TransferSafetyItem, 0, expectedTotal)
			}
			all = append(all, page.Items...)
		}
		if expectedTotal > 0 && len(all) > expectedTotal {
			return nil, fmt.Errorf("安全索引分页条数异常: 已接收 %d 超过声明总数 %d", len(all), expectedTotal)
		}
		if !page.HasMore {
			if expectedTotal > 0 && len(all) != expectedTotal {
				return nil, fmt.Errorf("安全索引分页结果不完整: 已接收 %d, 期望总数 %d", len(all), expectedTotal)
			}
			if all == nil {
				return []TransferSafetyItem{}, nil
			}
			return all, nil
		}
		nextCursor := strings.TrimSpace(page.NextCursor)
		if len(page.Items) == 0 || nextCursor == "" || nextCursor == cursor {
			return nil, fmt.Errorf("安全索引分页游标未推进: cursor=%q next=%q items=%d", cursor, nextCursor, len(page.Items))
		}
		cursor = nextCursor
	}
	return nil, fmt.Errorf("安全索引分页超过最大页数限制 (%d)", maxTransferSafetyPages)
}

// ListTransferSafetyPage 按一致快照游标与条数/字节预算拉取单页安全索引记录。
func (c *HostClient) ListTransferSafetyPage(ctx context.Context, snapshotID, cursor string, limit int, maxBytes int64) (*TransferSafetyPage, error) {
	q := url.Values{}
	if strings.TrimSpace(snapshotID) != "" {
		q.Set("snapshot_id", strings.TrimSpace(snapshotID))
	}
	if strings.TrimSpace(cursor) != "" {
		q.Set("cursor", strings.TrimSpace(cursor))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if maxBytes > 0 {
		q.Set("max_bytes", strconv.FormatInt(maxBytes, 10))
	}
	path := "/host/v1/transfer/safety-index"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out TransferSafetyPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListTransferHistorySince 按 since_id 游标增量拉取整理历史（用于重启后补拉丢弃的 transfer.complete 事件）。
func (c *HostClient) ListTransferHistorySince(ctx context.Context, sinceID int64, limit int) (*TransferHistoryPage, error) {
	q := url.Values{}
	if sinceID > 0 {
		q.Set("since_id", strconv.FormatInt(sinceID, 10))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/host/v1/transfer/history"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out TransferHistoryPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- Emby 媒体服用户与刷新受权能力 ----------------

// ListEmbyServers 获取全部已配置 Emby 实例的用户与媒体库文件夹列表。
func (c *HostClient) ListEmbyServers(ctx context.Context) ([]EmbyServerInfo, error) {
	var out struct {
		Servers []EmbyServerInfo `json:"servers"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/mediaserver/emby/servers", nil, &out); err != nil {
		return nil, err
	}
	return out.Servers, nil
}

// GetEmbyUser 查询指定 Emby 用户的完整详情与服务器媒体库列表。
func (c *HostClient) GetEmbyUser(ctx context.Context, server, userID string) (string, *EmbyUserSummary, []EmbyFolder, error) {
	q := url.Values{}
	q.Set("user_id", userID)
	if server != "" {
		q.Set("server", server)
	}
	var out struct {
		Server  string           `json:"server"`
		User    *EmbyUserSummary `json:"user"`
		Folders []EmbyFolder     `json:"folders"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/mediaserver/emby/user?"+q.Encode(), nil, &out); err != nil {
		return "", nil, nil, err
	}
	return out.Server, out.User, out.Folders, nil
}

// CreateEmbyUser 在 Emby 服务器新建账号。
func (c *HostClient) CreateEmbyUser(ctx context.Context, req CreateEmbyUserRequest) (*CreateEmbyUserResponse, error) {
	var out CreateEmbyUserResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/emby/user/create", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateEmbyUser 更新 Emby 用户（改名/改密/改 Policy）。
func (c *HostClient) UpdateEmbyUser(ctx context.Context, req UpdateEmbyUserRequest) (*APIResponse, error) {
	var out APIResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/emby/user/update", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteEmbyUser 从指定 Emby 服务器删除账号。
func (c *HostClient) DeleteEmbyUser(ctx context.Context, server, userID string) (*APIResponse, error) {
	var out APIResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/emby/user/delete", DeleteEmbyUserRequest{
		Server: server,
		UserID: userID,
	}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RefreshMediaServer 请求宿主刷新媒体服（by_path | item | library | scheduled_task）。
func (c *HostClient) RefreshMediaServer(ctx context.Context, req MediaServerRefreshRequest) (*MediaServerRefreshResponse, error) {
	var out MediaServerRefreshResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/refresh", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- 本地 MP 用户受权能力 ----------------

// ListMPUsers 获取本地 MoviePilot 用户摘要列表。
func (c *HostClient) ListMPUsers(ctx context.Context) ([]MPUserSummary, error) {
	var out struct {
		Users []MPUserSummary `json:"users"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/users", nil, &out); err != nil {
		return nil, err
	}
	return out.Users, nil
}

// SetMPUserStatus 启用或禁用本地非超管用户。
func (c *HostClient) SetMPUserStatus(ctx context.Context, username string, isActive bool) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/users/status", SetMPUserStatusRequest{
		Username: username,
		IsActive: isActive,
	}, nil)
}

// RenameMPUserCascade 全表级联迁移本地用户名（user / subscribe / subscribehistory / userconfig）。
func (c *HostClient) RenameMPUserCascade(ctx context.Context, oldUsername, newUsername string) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/users/rename", RenameMPUserRequest{
		OldUsername: oldUsername,
		NewUsername: newUsername,
	}, nil)
}

// DeleteMPUser 删除本地非超管用户及其 userconfig。
func (c *HostClient) DeleteMPUser(ctx context.Context, username string) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/users/delete", DeleteMPUserRequest{
		Username: username,
	}, nil)
}

// ---------------- 订阅受权能力 ----------------

// ListSubscribes 查询全部或指定用户的活跃订阅列表（默认仅返回 N/R/H 状态，不含暂停 S 与待定 P）。
// 如需同时包含暂停（S）和待定（P）状态的全部未归档订阅，请使用 ListAllSubscribes。
func (c *HostClient) ListSubscribes(ctx context.Context, username string) ([]SubscribeItem, error) {
	return c.listSubscribes(ctx, username, false)
}

// ListAllSubscribes 查询全部或指定用户的全部未归档订阅列表（包含 N/R/H/S/P，含暂停与待定状态；需 subscribe:read 权限）。
// 向宿主发送 GET /host/v1/subscribes?include_inactive=true（若指定 username 则同时携带 username 查询参数）。
func (c *HostClient) ListAllSubscribes(ctx context.Context, username string) ([]SubscribeItem, error) {
	return c.listSubscribes(ctx, username, true)
}

func (c *HostClient) listSubscribes(ctx context.Context, username string, includeInactive bool) ([]SubscribeItem, error) {
	q := url.Values{}
	if username != "" {
		q.Set("username", username)
	}
	if includeInactive {
		q.Set("include_inactive", "true")
	}
	path := "/host/v1/subscribes"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out struct {
		Items []SubscribeItem `json:"items"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// UserHasSubscribe 检查指定用户是否已拥有同媒体/同季活跃订阅。
func (c *HostClient) UserHasSubscribe(ctx context.Context, req SubscribeExistsRequest) (bool, error) {
	var out struct {
		Exists bool `json:"exists"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/exists", req, &out); err != nil {
		return false, err
	}
	return out.Exists, nil
}

// AddSubscribe 请求宿主提交正式订阅（带 skip_intercept 避免二次拦截，带 skip_notify 可跳过核心 subscribeAdded 默认通知）。
func (c *HostClient) AddSubscribe(ctx context.Context, req AddSubscribeRequest) (*AddSubscribeResponse, error) {
	var out AddSubscribeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/add", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AddSubscribeHistory 将手动入库的求片归档至订阅历史。
func (c *HostClient) AddSubscribeHistory(ctx context.Context, req AddSubscribeRequest) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/history", req, nil)
}

// ListSubscribeHistory 按 id 倒序分页查询已完成归档的订阅历史摘要（需要 subscribe:read 权限）。
func (c *HostClient) ListSubscribeHistory(ctx context.Context, limit int) ([]SubscribeHistoryItem, error) {
	path := "/host/v1/subscribes/history"
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}
	var out struct {
		Items []SubscribeHistoryItem `json:"items"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// DeleteUserSubscribes 加锁清理指定用户的全部订阅（宿主同时负责广播 SubscribeDeleted）。
func (c *HostClient) DeleteUserSubscribes(ctx context.Context, username string) (*DeleteUserSubscribesResponse, error) {
	var out DeleteUserSubscribesResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/delete", DeleteUserSubscribesRequest{
		Username: username,
	}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- 通知与事件 ----------------

// SendMessage 经由宿主发送通知（支持 Telegram 海报 + 内联按钮并返回 message_id）。
func (c *HostClient) SendMessage(ctx context.Context, req NotifyMessageRequest) (*NotifySendResponse, error) {
	var out NotifySendResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/notify/send", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// EditMessage 经由宿主原地编辑通知（如审批按钮点击后刷新状态并移除按钮）。
func (c *HostClient) EditMessage(ctx context.Context, req NotifyMessageRequest) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/notify/edit", req, nil)
}

// CheckTGApprover 校验 Telegram 操作人是否具备管理员审批权限。
func (c *HostClient) CheckTGApprover(ctx context.Context, req CheckTGApproverRequest) (bool, error) {
	var out CheckTGApproverResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/notify/tg-approvers", req, &out); err != nil {
		return false, err
	}
	return out.Authorized, nil
}

// EmitEvent 向宿主事件总线广播标准事件（如 subscribe.deleted）。
func (c *HostClient) EmitEvent(ctx context.Context, eventType string, payload map[string]any) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/events/emit", PluginEvent{
		Type:    eventType,
		Payload: payload,
	}, nil)
}

// ---------------- 阶段 B：海拉鲁级能力桥客户端 ----------------

// ListDirectories 获取宿主已配置的下载/媒体库/STRM 目录映射。
func (c *HostClient) ListDirectories(ctx context.Context) ([]DirectoryMapping, error) {
	var out struct {
		Directories []DirectoryMapping `json:"directories"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/directories", nil, &out); err != nil {
		return nil, err
	}
	return out.Directories, nil
}

// ListStorageFiles 列出已配置媒体库根目录下的文件（支持 local / u115 等存储）。
func (c *HostClient) ListStorageFiles(ctx context.Context, storage, dirPath string) ([]StorageEntry, error) {
	q := url.Values{}
	if storage != "" {
		q.Set("storage", storage)
	}
	if dirPath != "" {
		q.Set("path", dirPath)
	}
	var out struct {
		Entries []StorageEntry `json:"entries"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/storage/list?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return out.Entries, nil
}

// ReadStorageStream 流式读取媒体库文件（支持 Range 头）；调用方须负责关闭返回的 ReadCloser。
func (c *HostClient) ReadStorageStream(ctx context.Context, storage, filePath, pickCode, rangeHeader string) (*http.Response, error) {
	if c == nil || c.socketPath == "" {
		return nil, errors.New("宿主客户端未初始化")
	}
	q := url.Values{}
	if storage != "" {
		q.Set("storage", storage)
	}
	if filePath != "" {
		q.Set("path", filePath)
	}
	if pickCode != "" {
		q.Set("pick_code", pickCode)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://plugin-host/host/v1/storage/read?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderPluginToken, c.token)
	req.Header.Set(HeaderMPPluginToken, c.token)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	client := c.streamClient
	if client == nil {
		client = c.httpClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("读取存储流失败: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, formatHostForbiddenError(resp, raw)
	}
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()
		return nil, formatHostStatusError(http.MethodGet, "/host/v1/storage/read", resp, raw)
	}
	return resp, nil
}

// GetStorageReadURL 请求宿主为 115 等云端文件签发 5 分钟短时 Range 流 URL（经 Neo-Warp 转发，不含 115 Cookie）。
func (c *HostClient) GetStorageReadURL(ctx context.Context, storage, filePath, pickCode string) (*StorageReadURLResponse, error) {
	q := url.Values{}
	q.Set("mode", "url")
	if storage != "" {
		q.Set("storage", storage)
	}
	if filePath != "" {
		q.Set("path", filePath)
	}
	if pickCode != "" {
		q.Set("pick_code", pickCode)
	}
	var out StorageReadURLResponse
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/storage/read?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WriteStorageFile 向已配置媒体库根目录写回字幕、封面或 NFO（使用流式 Multipart 上传，避免 base64 膨胀；宿主强校验扩展名白名单、≤20MB 与根内路径）。
func (c *HostClient) WriteStorageFile(ctx context.Context, target, storage, destPath string, content []byte, overwrite bool) (*StorageWriteResponse, error) {
	if c == nil || c.socketPath == "" {
		return nil, errors.New("宿主客户端未初始化")
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("target", target)
	if storage != "" {
		_ = mw.WriteField("storage", storage)
	}
	_ = mw.WriteField("path", destPath)
	if overwrite {
		_ = mw.WriteField("overwrite", "true")
	}
	fw, err := mw.CreateFormFile("file", filepath.Base(destPath))
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(content); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}

	cli, reqCtx, cancel := c.requestClientAndContext(ctx, c.effectiveTimeout())
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://plugin-host/host/v1/storage/write", bytes.NewReader(buf.Bytes()))
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderPluginToken, c.token)
	req.Header.Set(HeaderMPPluginToken, c.token)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := cli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("调用宿主 POST /host/v1/storage/write 失败: %w", err)
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("读取宿主响应失败: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, formatHostForbiddenError(resp, rawResp)
	}
	if resp.StatusCode >= 400 {
		return nil, formatHostStatusError(http.MethodPost, "/host/v1/storage/write", resp, rawResp)
	}
	var out StorageWriteResponse
	if err := json.Unmarshal(rawResp, &out); err != nil {
		return nil, fmt.Errorf("解码 storage/write 响应失败: %w", err)
	}
	return &out, nil
}

// RecognizeMedia 调用宿主 NeoLex v2 媒体识别引擎。
func (c *HostClient) RecognizeMedia(ctx context.Context, req MediaRecognizeRequest) (*MediaRecognizeResponse, error) {
	var out MediaRecognizeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/media/recognize", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ScrapeLocalMedia 请求宿主对受控本地媒体库/STRM 目录内的单个文件或目录执行受控本地刮削（需 storage:write 权限，能力标识 media.scrape.local.v1）。
// Mode 支持 ""（沿用宿主系统策略）、LocalScrapeModeMissingOnly（"missing_only"）与 LocalScrapeModeForceAll（"force_all"）。
// 刮削可能涉及远端元数据查询与多张图片下载，默认采用长操作超时（ctx 已指定 Deadline 时以 ctx 为准）。
func (c *HostClient) ScrapeLocalMedia(ctx context.Context, req LocalMediaScrapeRequest) (*LocalMediaScrapeResponse, error) {
	if strings.TrimSpace(req.Path) == "" {
		return nil, errors.New("本地刮削路径 path 不能为空")
	}
	switch strings.ToLower(strings.TrimSpace(req.Mode)) {
	case LocalScrapeModeDefault, LocalScrapeModeMissingOnly, LocalScrapeModeForceAll:
	default:
		return nil, fmt.Errorf("无效的刮削覆盖模式 mode=%q（仅支持空值、missing_only 或 force_all）", strings.TrimSpace(req.Mode))
	}
	if req.Season != nil && *req.Season < 0 {
		return nil, errors.New("season 不能为负数")
	}
	if req.Episode != nil && *req.Episode < 0 {
		return nil, errors.New("episode 不能为负数")
	}
	var out LocalMediaScrapeResponse
	if err := c.doJSONLong(ctx, http.MethodPost, "/host/v1/media/scrape/local", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetTMDBMetadata 查询复用宿主缓存与代理的 TMDB 元数据（mediaType 为 "movie" 或 "tv"）。
func (c *HostClient) GetTMDBMetadata(ctx context.Context, mediaType string, tmdbID int, language string) (*TMDBMetadataResponse, error) {
	path := fmt.Sprintf("/host/v1/metadata/tmdb/%s/%d", url.PathEscape(strings.TrimSpace(mediaType)), tmdbID)
	if strings.TrimSpace(language) != "" {
		path += "?language=" + url.QueryEscape(strings.TrimSpace(language))
	}
	var out TMDBMetadataResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetTMDBTVEpisodes 查询 TMDB TV 逐集公开元数据（需要 metadata:read 权限）。
// season 为 nil 时返回全剧各季逐集；非 nil 时仅返回指定季（支持 season=0 特别篇）。
func (c *HostClient) GetTMDBTVEpisodes(ctx context.Context, tmdbID int, season *int) (*TMDBTVEpisodesResponse, error) {
	return c.GetTMDBTVEpisodesWithOptions(ctx, tmdbID, TMDBTVEpisodesOptions{Season: season})
}

// GetTMDBTVEpisodesWithLanguage 查询 TMDB TV 逐集公开元数据并支持可选语言覆盖（需要 metadata:read 权限）。
func (c *HostClient) GetTMDBTVEpisodesWithLanguage(ctx context.Context, tmdbID int, season *int, language string) (*TMDBTVEpisodesResponse, error) {
	return c.GetTMDBTVEpisodesWithOptions(ctx, tmdbID, TMDBTVEpisodesOptions{Season: season, Language: language})
}

// GetTMDBTVEpisodesWithOptions 查询 TMDB TV 逐集公开元数据并支持可选季、语言与剧集组（episode_group）参数（需要 metadata:read 权限）。
// 当 opts.EpisodeGroup 非空时，会先探测宿主是否宣告 HostFeatureTMDBEpisodeGroup，避免旧宿主静默忽略 episode_group 返回默认分组导致误判。
func (c *HostClient) GetTMDBTVEpisodesWithOptions(ctx context.Context, tmdbID int, opts TMDBTVEpisodesOptions) (*TMDBTVEpisodesResponse, error) {
	if tmdbID <= 0 {
		return nil, errors.New("tmdb_id 必须为正整数")
	}
	cleanGroup, err := ValidateTMDBEpisodeGroup(opts.EpisodeGroup)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	if opts.Season != nil {
		if *opts.Season < 0 {
			return nil, errors.New("season 必须为非负整数")
		}
		q.Set("season", strconv.Itoa(*opts.Season))
	}
	if lang := strings.TrimSpace(opts.Language); lang != "" {
		q.Set("language", lang)
	}
	if cleanGroup != "" {
		if err := c.requireHostFeature(ctx, HostFeatureTMDBEpisodeGroup, "TMDB 剧集组查询"); err != nil {
			return nil, err
		}
		q.Set("episode_group", cleanGroup)
	}
	path := fmt.Sprintf("/host/v1/metadata/tmdb/tv/%d/episodes", tmdbID)
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out TMDBTVEpisodesResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Seasons == nil {
		out.Seasons = []TMDBSeasonEpisodes{}
	}
	if out.Episodes == nil {
		out.Episodes = []TMDBEpisodeItem{}
	}
	return &out, nil
}

// GetDownloadContext 按 download_hash 查询严格脱敏后的只读下载上下文（需要 downloader:read 权限）。
func (c *HostClient) GetDownloadContext(ctx context.Context, hash string) (*DownloadContextResponse, error) {
	cleanHash := strings.TrimSpace(hash)
	if cleanHash == "" {
		return nil, errors.New("download_hash 不能为空")
	}
	path := "/host/v1/download/context?hash=" + url.QueryEscape(cleanHash)
	var out DownloadContextResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListSites 获取宿主脱敏站点列表（不含 Cookie、UA、Token、代理凭据）。
func (c *HostClient) ListSites(ctx context.Context) ([]SiteSummary, error) {
	var out struct {
		Sites []SiteSummary `json:"sites"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/sites", nil, &out); err != nil {
		return nil, err
	}
	return out.Sites, nil
}

// ListSiteUserData 获取当前受管站点脱敏后的最新每站点用户统计快照（需独立只读权限 site:userdata:read，能力位 site.userdata.v1）。
// 尚未采集到任何受管站点用户统计时返回 Ready=false 与非 nil 空切片 Items=[]；老宿主不支持时包装 ErrUnsupportedCapability。
func (c *HostClient) ListSiteUserData(ctx context.Context) (*SiteUserDataResponse, error) {
	var out SiteUserDataResponse
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/sites/user-data", nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []SiteUserDataItem{}
	}
	return &out, nil
}

// RefreshSiteUserData 请求宿主受控触发指定或全部已启用非公开站点的用户统计刷新（需独立高危权限 site:userdata:refresh，能力位 site.userdata_refresh.v1）。
// 受宿主冷却限流（冷却期内返回 429 HostRateLimitError）、并发合并与并发度上限保护；
// 老宿主不支持该端点返回 404/405/501 时统一包装为 ErrUnsupportedCapability。
func (c *HostClient) RefreshSiteUserData(ctx context.Context, req SiteUserDataRefreshRequest) (*SiteUserDataRefreshResponse, error) {
	var out SiteUserDataRefreshResponse
	if err := c.doJSONLong(ctx, http.MethodPost, "/host/v1/sites/user-data/refresh", req, &out); err != nil {
		return nil, err
	}
	if out.Results == nil {
		out.Results = []SiteUserDataRefreshSiteResult{}
	}
	return &out, nil
}

// BrowseSite 按站点 Schema 浏览最新候选（Keyword 为空）或站内搜索，返回脱敏候选项（能力位 site.browse.v1，权限 site:fetch）。
// 候选项的 TorrentID 可直接传给 FetchSiteTorrent；宿主不向插件暴露 Cookie/passkey/原始 enclosure。
func (c *HostClient) BrowseSite(ctx context.Context, req SiteBrowseRequest) (*SiteBrowseResponse, error) {
	var out SiteBrowseResponse
	if err := c.doJSONWithTimeout(ctx, 75*time.Second, http.MethodPost, "/host/v1/sites/browse", req, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []SiteBrowseItem{}
	}
	return &out, nil
}

// SiteFetch 请求宿主代表指定站点发起受控 HTTP GET/POST 请求（按 target=web|api 自动注入站点 Cookie 或 API Key、UA 与代理，严格同源/路径边界与 SSRF 校验，凭据永不出宿主）。
// 当 ctx 未设置 Deadline 时，按 req.TimeoutSeconds（未传则按宿主 30s 上限，兼容站点自定义超时与流控等待）预留 10s 余量（默认 40s，且不低于 SetTimeout）；
// 手动/交互调用方如需自定义收紧或放宽，请显式传入带 Deadline 的 ctx。
func (c *HostClient) SiteFetch(ctx context.Context, req SiteFetchRequest) (*SiteFetchResponse, error) {
	var out SiteFetchResponse
	fallbackTimeout := c.effectiveProxyFetchTimeout(req.TimeoutSeconds, siteFetchHostMaxTimeout, siteFetchHostMaxTimeout)
	if err := c.doJSONWithTimeout(ctx, fallbackTimeout, http.MethodPost, "/host/v1/sites/fetch", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// FetchSiteTorrent 请求宿主代表指定站点安全抓取并校验 .torrent 文件（复用站点 Schema、API 换票、RSS 密钥、Cookie/Passkey 与代理配置，凭据与临时链接永不出宿主）。
// 返回的 SiteFetchTorrentResponse.Data 已自动完成 Base64 解码，可直接获取完整无损的 .torrent 原始字节。
// 当 ctx 未设置 Deadline 时，按 req.TimeoutSeconds（封顶宿主 60s 上限；未传时按宿主 60s 上限对齐以兼容站点配置超时）预留 10s 通信/流控余量（默认 70s，且不低于 SetTimeout）；
// 手动/交互调用方如需自定义收紧或放宽，请显式传入带 Deadline 的 ctx。
func (c *HostClient) FetchSiteTorrent(ctx context.Context, req SiteFetchTorrentRequest) (*SiteFetchTorrentResponse, error) {
	var out SiteFetchTorrentResponse
	fallbackTimeout := c.effectiveProxyFetchTimeout(req.TimeoutSeconds, siteFetchTorrentHostMaxTimeout, siteFetchTorrentHostMaxTimeout)
	if err := c.doJSONWithTimeout(ctx, fallbackTimeout, http.MethodPost, "/host/v1/sites/fetch-torrent", req, &out); err != nil {
		return nil, err
	}
	if strings.TrimSpace(out.DataBase64) == "" {
		return nil, errors.New("宿主返回的种子响应缺少有效 data_base64 内容")
	}
	decoded, err := base64.StdEncoding.DecodeString(out.DataBase64)
	if err != nil {
		return nil, fmt.Errorf("解码宿主返回的种子 Base64 内容失败: %w", err)
	}
	out.Data = decoded
	return &out, nil
}

// CheckMediaExists 查询媒体库（Emby/Jellyfin/本地快照/近期整理）是否已存在指定影片或各季集数，
// 并在宿主支持 mediaserver.exists.libraries.v1 时返回 Emby/Jellyfin 脱敏媒体库定位字段（server_id/library_ids/locations）。
func (c *HostClient) CheckMediaExists(ctx context.Context, req MediaExistsRequest) (*MediaExistsResponse, error) {
	var out MediaExistsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/media/exists", req, &out); err != nil {
		return nil, err
	}
	if out.LibraryIDs == nil {
		out.LibraryIDs = []string{}
	}
	if out.Locations == nil {
		out.Locations = []MediaExistsLocation{}
	}
	if !out.Exists && (out.MovieExists || len(out.SeasonEpisodes) > 0 || len(out.Locations) > 0) {
		out.Exists = true
	}
	return &out, nil
}

// GetDoubanMetadata 通过宿主 DoubanClient（复用代理与缓存）查询豆瓣条目详情。
func (c *HostClient) GetDoubanMetadata(ctx context.Context, doubanID string, mediaType string) (*DoubanMetadataResponse, error) {
	path := fmt.Sprintf("/host/v1/metadata/douban/%s", url.PathEscape(strings.TrimSpace(doubanID)))
	if strings.TrimSpace(mediaType) != "" {
		path += "?type=" + url.QueryEscape(strings.TrimSpace(mediaType))
	}
	var out DoubanMetadataResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MatchTMDBMetadata 按名称、年份、类型与季数复用宿主 TMDB 凭据与缓存匹配最佳 TMDB 条目详情。
func (c *HostClient) MatchTMDBMetadata(ctx context.Context, req TMDBMatchRequest) (*TMDBMetadataResponse, error) {
	var out TMDBMetadataResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/metadata/tmdb/match", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// FetchRSSFeed 通过宿主网络客户端（可选复用系统 PROXY_HOST，凭据永不出宿主）抓取 RSS XML 内容。
// 当 ctx 未设置 Deadline 时，按 req.TimeoutSec（默认 60s，宿主上限 240s）预留 10s 余量（默认 70s、上限 250s，且不低于 SetTimeout）；
// 手动/交互调用方如需自定义收紧或放宽，请显式传入带 Deadline 的 ctx。
func (c *HostClient) FetchRSSFeed(ctx context.Context, req RSSFetchRequest) (*RSSFetchResponse, error) {
	var out RSSFetchResponse
	fallbackTimeout := c.effectiveProxyFetchTimeout(req.TimeoutSec, rssFetchHostDefaultTimeout, rssFetchHostMaxTimeout)
	if err := c.doJSONWithTimeout(ctx, fallbackTimeout, http.MethodPost, "/host/v1/metadata/rss-fetch", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CallPlugin 发起跨插件 RPC 调用（需声明并获授权 plugin:call:<target>，且目标插件 exports 导出该动作）。
// 若处于嵌套跨插件调用链路中，会自动沿用入站 CallDepth 以便宿主执行深度上限（4）拦截。
func (c *HostClient) CallPlugin(ctx context.Context, targetPluginID, action string, reqBody any, respOut any) error {
	cleanAction := strings.TrimPrefix(strings.TrimSpace(action), "/")
	path := fmt.Sprintf("/host/v1/plugins/%s/call/%s", url.PathEscape(strings.TrimSpace(targetPluginID)), cleanAction)
	headers := map[string]string{}
	if depth := CallDepthFromContext(ctx); depth > 0 {
		headers[HeaderCallDepth] = strconv.Itoa(depth)
	}
	return c.doJSONWithHeaders(ctx, http.MethodPost, path, headers, reqBody, respOut)
}

// SetSubscribeState 批量暂停或恢复指定订阅（state 为 "R" 或 "S"）。
func (c *HostClient) SetSubscribeState(ctx context.Context, req SetSubscribeStateRequest) (*SetSubscribeStateResponse, error) {
	var out SetSubscribeStateResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/state", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RemoveSubscribes 按订阅 ID 批量取消订阅。
func (c *HostClient) RemoveSubscribes(ctx context.Context, ids []int64) (*RemoveSubscribesResponse, error) {
	var out RemoveSubscribesResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/remove", RemoveSubscribesRequest{IDs: ids}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RefreshSubscribeProgress 请求宿主重算指定订阅的缺集与完成进度（需 subscribe:write 权限）。
func (c *HostClient) RefreshSubscribeProgress(ctx context.Context, subscribeID int64) (*SubscribeMutationResponse, error) {
	var out SubscribeMutationResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/refresh-progress", RefreshSubscribeProgressRequest{
		SubscribeID: subscribeID,
	}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// BackfillSubscribeEpisodes 请求宿主受控回填指定订阅的已入库集数并重算缺集进度（需 subscribe:write 权限）。
func (c *HostClient) BackfillSubscribeEpisodes(ctx context.Context, req BackfillSubscribeEpisodesRequest) (*SubscribeMutationResponse, error) {
	var out SubscribeMutationResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/backfill-episodes", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RollbackSubscribeEpisodes 请求宿主受控回退指定订阅的已完成集数、同步清理受影响集洗版态并重算缺集进度（需 subscribe:write 权限）。
func (c *HostClient) RollbackSubscribeEpisodes(ctx context.Context, req RollbackSubscribeEpisodesRequest) (*RollbackSubscribeEpisodesResponse, error) {
	var out RollbackSubscribeEpisodesResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/rollback-episodes", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MutateSubscribeBestVersion 请求宿主执行受控洗版达标（mark_satisfied）或优先级回滚（rollback）动作（需 subscribe:write 权限）。
func (c *HostClient) MutateSubscribeBestVersion(ctx context.Context, req MutateSubscribeBestVersionRequest) (*SubscribeMutationResponse, error) {
	var out SubscribeMutationResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/best-version", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CheckMediaLibraryExists 查询指定电影或剧集季在媒体库中的存在与完整度。
func (c *HostClient) CheckMediaLibraryExists(ctx context.Context, req MediaLibraryExistsRequest) (*MediaLibraryExistsResponse, error) {
	var out MediaLibraryExistsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/exists", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetMetadataOptions 获取宿主过滤规则组、下载器名称、存储枚举及代理启用状态（不含任何凭据）。
func (c *HostClient) GetMetadataOptions(ctx context.Context) (*MetadataOptionsResponse, error) {
	var out MetadataOptionsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/metadata/options", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SearchMedia 复用宿主元数据聚合器按来源/外部 ID/关键词检索标准化影视信息；
// 支持传入可选 Season 参与非 TMDB 剧集按季匹配（能力位 HostFeatureMetadataIdentityConvertSeason），
// 以及携带合法插件动态 MediaSource 触发宿主受控跨源转换（能力位 HostFeatureMetadataIdentityConvertDynamic）。
// 若处于 media.recognize_convert 同步钩子链路中，会自动沿用入站转换深度与链路头以便宿主防重入递归校验。
func (c *HostClient) SearchMedia(ctx context.Context, req MediaSearchRequest) (*MediaSearchResponse, error) {
	var out MediaSearchResponse
	trace := MediaConvertTraceFromContext(ctx)
	if trace.Depth > 0 || len(trace.VisitedSources) > 0 || len(trace.VisitedPlugins) > 0 {
		headers := make(map[string]string, 2)
		if trace.Depth > 0 {
			headers[HeaderMediaConvertDepth] = strconv.Itoa(trace.Depth)
		}
		if trail := FormatMediaConvertTrailHeader(trace); trail != "" {
			headers[HeaderMediaConvertTrail] = trail
		}
		if err := c.doJSONWithHeaders(ctx, http.MethodPost, "/host/v1/metadata/search", headers, req, &out); err != nil {
			return nil, err
		}
		return &out, nil
	}
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/metadata/search", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ConvertMediaIdentity 是 SearchMedia 的轻量跨源身份转换包装，
// 支持将内置非 TMDB 来源（含可选 Season）或插件动态 MediaSource 转换为标准媒体身份（默认目标 TMDB）。
func (c *HostClient) ConvertMediaIdentity(ctx context.Context, req MediaIdentityConvertRequest) (*MediaCandidate, error) {
	if strings.TrimSpace(req.Source) == "" {
		return nil, errors.New("source 不能为空")
	}
	if strings.TrimSpace(req.MediaID) == "" {
		return nil, errors.New("media_id 不能为空")
	}
	if req.Season != nil && *req.Season < 0 {
		return nil, fmt.Errorf("season 不能为负数 (%d)", *req.Season)
	}
	target := strings.ToLower(strings.TrimSpace(req.TargetSource))
	if target != "" && target != "tmdb" && target != "themoviedb" {
		return nil, fmt.Errorf("暂不支持目标来源 %q（当前仅支持 tmdb）", req.TargetSource)
	}
	res, err := c.SearchMedia(ctx, MediaSearchRequest{
		Source:  req.Source,
		MediaID: req.MediaID,
		Type:    req.Type,
		Year:    req.Year,
		Season:  req.Season,
	})
	if err != nil {
		return nil, err
	}
	if res == nil || len(res.Items) == 0 {
		return nil, nil
	}
	cand := res.Items[0]
	return &cand, nil
}

// NetFetch 委托宿主代发受 SSRF 防护保护的外网 HTTP GET/POST/PUT 请求（可选走宿主全局代理，代理凭据永不出宿主，不携带站点 Cookie；需要 net:fetch 权限）。
// 可通过 req.FollowRedirects=false 禁用重定向跟随（能力标识 HostFeatureNetFetchNoRedirect），并在返回 3xx 时通过独立字段 Location 获取清洗后的跳转目标（能力标识 HostFeatureNetFetchRedirectLocation）；
// 可通过 req.IncludeResponseCookies=true 显式 opt-in 获取独立切片字段 SetCookies（能力标识 HostFeatureNetFetchCookies）；默认响应头 Headers 严格仅返回安全白名单字段（含 X-Request-Id/X-Trace-Id/CF-Ray）。
// 当 ctx 未设置 Deadline 时，按 req.TimeoutSeconds（宿主默认 18s、上限 30s）预留 10s 余量并与默认超时取较大值（35s~40s，且不低于 SetTimeout）；
// 手动/交互调用方如需自定义收紧或放宽，请显式传入带 Deadline 的 ctx。
func (c *HostClient) NetFetch(ctx context.Context, req NetFetchRequest) (*NetFetchResponse, error) {
	var out NetFetchResponse
	fallbackTimeout := c.effectiveProxyFetchTimeout(req.TimeoutSeconds, netFetchHostDefaultTimeout, netFetchHostMaxTimeout)
	if err := c.doJSONWithTimeout(ctx, fallbackTimeout, http.MethodPost, "/host/v1/net/fetch", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- 轻量只读媒体库聚合、文件目标与沙箱安全封面 ----------------

// ListLibraryMedia 分页查询基于宿主现有记录聚合的只读媒体库作品列表（不触发扫盘，响应不含任何物理路径；需要 metadata:read 权限）。
func (c *HostClient) ListLibraryMedia(ctx context.Context, query LibraryMediaQuery) (*LibraryMediaPage, error) {
	q := url.Values{}
	if t := strings.TrimSpace(query.Type); t != "" {
		q.Set("type", t)
	}
	if kw := strings.TrimSpace(query.Query); kw != "" {
		q.Set("query", kw)
	}
	if query.Page > 0 {
		q.Set("page", strconv.Itoa(query.Page))
	}
	if query.PageSize > 0 {
		q.Set("page_size", strconv.Itoa(query.PageSize))
	}
	path := "/host/v1/library/media"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out LibraryMediaPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []LibraryMediaItem{}
	}
	return &out, nil
}

// ListLibraryTargets 分页查询指定作品位于当前授权目录内的文件目标清单（可直接传给 ReadStorageStream；需要 storage:read 权限）。
func (c *HostClient) ListLibraryTargets(ctx context.Context, query LibraryTargetQuery) (*LibraryTargetPage, error) {
	mediaID := strings.TrimSpace(query.MediaID)
	if mediaID == "" {
		return nil, errors.New("media_id 不能为空")
	}
	q := url.Values{}
	if query.Season != nil {
		q.Set("season", strconv.Itoa(*query.Season))
	}
	if query.Page > 0 {
		q.Set("page", strconv.Itoa(query.Page))
	}
	if query.PageSize > 0 {
		q.Set("page_size", strconv.Itoa(query.PageSize))
	}
	path := "/host/v1/library/media/" + url.PathEscape(mediaID) + "/targets"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out LibraryTargetPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []LibraryTargetItem{}
	}
	return &out, nil
}

// ResolveLibraryArtwork 将受控封面引用解析为可供社区隔离 iframe 直接 <img src> 加载的短时安全只读 URL（需要 metadata:read 权限）。
func (c *HostClient) ResolveLibraryArtwork(ctx context.Context, req ResolveLibraryArtworkRequest) (*ResolveLibraryArtworkResponse, error) {
	var out ResolveLibraryArtworkResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/library/artwork/resolve", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- 宿主运行时能力探测（免提高 min_core_version 优雅降级） ----------------

// GetHostCapabilities 查询宿主当前版本、协议版本、已启用的特性清单与当前插件已获授权权限。
// 对不支持该端点的老版本宿主（HTTP 404/405/501），返回同时包装 ErrUnsupportedCapability 与底层宿主状态码的错误。
func (c *HostClient) GetHostCapabilities(ctx context.Context) (*HostCapabilitiesResponse, error) {
	var out HostCapabilitiesResponse
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/capabilities", nil, &out); err != nil {
		return nil, err
	}
	if out.Features == nil {
		out.Features = []string{}
	}
	return &out, nil
}

// HasHostFeature 便捷探测宿主是否支持指定能力特性；若宿主较老不支持探测端点或调用失败则安全降级返回 false。
func (c *HostClient) HasHostFeature(ctx context.Context, feature string) bool {
	caps, err := c.GetHostCapabilities(ctx)
	if err != nil {
		return false
	}
	return caps.HasFeature(feature)
}

// ---------------- 年度报告三源只读统计客户端（MoviePilot / Emby / Plex） ----------------

// ListAnnualMediaServers 查询宿主已配置的 Emby / Jellyfin / Plex 媒体服概览及脱敏用户列表（需要 mediaserver:read 权限）。
func (c *HostClient) ListAnnualMediaServers(ctx context.Context) ([]AnnualMediaServerOverview, error) {
	var out struct {
		Servers []AnnualMediaServerOverview `json:"servers"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/stats/mediaservers", nil, &out); err != nil {
		return nil, err
	}
	if out.Servers == nil {
		out.Servers = []AnnualMediaServerOverview{}
	}
	return out.Servers, nil
}

// GetMPAnnualStats 请求宿主原地聚合 MoviePilot 年度自动化运维与多云馆藏报告数据。
func (c *HostClient) GetMPAnnualStats(ctx context.Context, query MPAnnualStatsQuery) (*MPAnnualStatsResponse, error) {
	var out MPAnnualStatsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/stats/mp-annual", query, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetEmbyAnnualStats 请求宿主采集指定 Emby / Jellyfin 实例的年度观影与馆藏报告数据（需要 mediaserver:read 权限）。
func (c *HostClient) GetEmbyAnnualStats(ctx context.Context, query EmbyAnnualStatsQuery) (*EmbyAnnualStatsResponse, error) {
	var out EmbyAnnualStatsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/emby/annual", query, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetPlexAnnualStats 请求宿主采集指定 Plex 实例的年度观影与 12 分区母带策展报告数据（需要 mediaserver:read 权限）。
func (c *HostClient) GetPlexAnnualStats(ctx context.Context, query PlexAnnualStatsQuery) (*PlexAnnualStatsResponse, error) {
	var out PlexAnnualStatsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/plex/annual", query, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
