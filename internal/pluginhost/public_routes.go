package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httputil"
	"net/textproto"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	// DefaultPublicRouteTimeout 为公开 Webhook 回调路由转发到插件 UDS 的默认超时上限。
	DefaultPublicRouteTimeout = 15 * time.Second

	defaultPublicRateCleanupInterval = 60 * time.Second
	defaultPublicRateIdleTTL         = 5 * time.Minute
	defaultPublicRateMaxEntries      = 4096

	maxPublicForwardedHeaderValues = 4
	maxPublicForwardedHeaderLen    = 4096
)

var publicRouteBaseAllowedHeaders = []string{
	"Content-Type",
	"Content-Length",
	"User-Agent",
	"Accept",
	"X-Request-Id",
}

type publicRateKey struct {
	pluginID  string
	routePath string
	clientIP  string
}

type publicRateBucket struct {
	tokens     float64
	lastRefill time.Time
	lastSeen   time.Time
	rpm        int
	burst      int
}

// publicRouteRateLimiter 实现按「插件 + 路由 + 客户端 IP」维度的并发安全令牌桶限流器，
// 内置惰性过期清理与最大桶数量硬上限，防止长期运行或伪造 IP 洪泛造成内存泄漏。
type publicRouteRateLimiter struct {
	mu              sync.Mutex
	buckets         map[publicRateKey]*publicRateBucket
	lastCleanup     time.Time
	cleanupInterval time.Duration
	idleTTL         time.Duration
	maxEntries      int
	now             func() time.Time
}

func newPublicRouteRateLimiter() *publicRouteRateLimiter {
	now := time.Now
	return &publicRouteRateLimiter{
		buckets:         make(map[publicRateKey]*publicRateBucket),
		lastCleanup:     now(),
		cleanupInterval: defaultPublicRateCleanupInterval,
		idleTTL:         defaultPublicRateIdleTTL,
		maxEntries:      defaultPublicRateMaxEntries,
		now:             now,
	}
}

// Allow 尝试消费 1 个令牌；被限流时返回 allowed=false 及建议重试秒数（至少 1s）。
func (l *publicRouteRateLimiter) Allow(pluginID, routePath, clientIP string, rpm, burst int) (allowed bool, retryAfterSec int) {
	if rpm <= 0 {
		rpm = pluginsdk.DefaultPublicRouteRatePerMinute
	}
	if rpm > pluginsdk.MaxPublicRouteRatePerMinute {
		rpm = pluginsdk.MaxPublicRouteRatePerMinute
	}
	if burst <= 0 {
		burst = 1
	}
	if burst > pluginsdk.MaxPublicRouteRateBurst {
		burst = pluginsdk.MaxPublicRouteRateBurst
	}

	ip := strings.TrimSpace(clientIP)
	if ip == "" {
		ip = "unknown"
	}
	key := publicRateKey{
		pluginID:  strings.ToLower(strings.TrimSpace(pluginID)),
		routePath: routePath,
		clientIP:  ip,
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	if l.buckets == nil {
		l.buckets = make(map[publicRateKey]*publicRateBucket)
	}
	if now.Sub(l.lastCleanup) >= l.cleanupInterval || len(l.buckets) >= l.maxEntries {
		l.evictLocked(now)
	}

	b, ok := l.buckets[key]
	if !ok {
		b = &publicRateBucket{
			tokens:     float64(burst),
			lastRefill: now,
			lastSeen:   now,
			rpm:        rpm,
			burst:      burst,
		}
		l.buckets[key] = b
	} else {
		ratePerSec := float64(rpm) / 60.0
		if elapsed := now.Sub(b.lastRefill).Seconds(); elapsed > 0 {
			b.tokens += elapsed * ratePerSec
		}
		if b.tokens > float64(burst) {
			b.tokens = float64(burst)
		}
		b.lastRefill = now
		b.lastSeen = now
		b.rpm = rpm
		b.burst = burst
	}

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}

	ratePerSec := float64(rpm) / 60.0
	need := 1.0 - b.tokens
	sec := int(math.Ceil(need / ratePerSec))
	if sec < 1 {
		sec = 1
	}
	return false, sec
}

// evictLocked 清理超过 idleTTL 未活跃的过期桶；若仍触及 maxEntries 硬上限则淘汰最旧的一批桶防 OOM。
func (l *publicRouteRateLimiter) evictLocked(now time.Time) {
	l.lastCleanup = now
	for k, b := range l.buckets {
		if now.Sub(b.lastSeen) >= l.idleTTL {
			delete(l.buckets, k)
		}
	}
	if l.maxEntries <= 0 || len(l.buckets) < l.maxEntries {
		return
	}
	type agedKey struct {
		key      publicRateKey
		lastSeen time.Time
	}
	items := make([]agedKey, 0, len(l.buckets))
	for k, b := range l.buckets {
		items = append(items, agedKey{key: k, lastSeen: b.lastSeen})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].lastSeen.Before(items[j].lastSeen)
	})
	targetRemain := l.maxEntries / 2
	if targetRemain < 1 {
		targetRemain = 1
	}
	dropCount := len(items) - targetRemain
	for i := 0; i < dropCount; i++ {
		delete(l.buckets, items[i].key)
	}
}

// BucketCount 返回当前活跃桶数量（供测试校验过期清理与防泄漏）。
func (l *publicRouteRateLimiter) BucketCount() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// ServePublicRoute 处理 opt-in 公开 Webhook 回调路由请求，强制执行：
// 1. 路径静态规范校验（禁止路径穿越、编码绕过、通配符与保留管理前缀）；
// 2. 多重 Fail-Closed 门控（插件存在、未卸载、已声明并获管理员授予 public:route、已启用、运行中、精确命中声明路由与方法白名单）；
// 3. 宿主边缘并发安全限流（429 + Retry-After）；
// 4. 请求体大小硬上限（413，拒绝向 UDS 注入超长负载）；
// 5. 入站头严格白名单重建（剥离全部敏感/内部头，仅保留基础安全头 + allowed_headers，覆盖注入 X-MP-Public-Route / X-MP-Client-IP / X-MP-Plugin-ID）；
// 6. 响应头加固（剥离 Set-Cookie 等）与精简脱敏审计日志（严禁记录鉴权头、query 或请求体）。
func (m *Manager) ServePublicRoute(w http.ResponseWriter, r *http.Request, pluginID, rawRestPath, clientIP, traceID string) {
	started := time.Now()
	normClientIP := strings.TrimSpace(clientIP)
	if normClientIP == "" {
		normClientIP = "unknown"
	}
	auditLog := func(pid, routePath string, status int, outcome string) {
		fields := map[string]any{
			"plugin_id":   pid,
			"route":       routePath,
			"method":      r.Method,
			"client_ip":   normClientIP,
			"status":      status,
			"duration_ms": time.Since(started).Milliseconds(),
			"outcome":     outcome,
		}
		if traceID != "" {
			fields["trace_id"] = traceID
		}
		level := "INFO"
		if status >= 400 {
			level = "WARN"
		}
		m.logHost(level, "plugin:public", "公开回调路由访问", fields)
	}

	if m == nil {
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "插件宿主未启用"})
		return
	}

	trimmedID := strings.TrimSpace(pluginID)
	if err := ValidatePluginID(trimmedID); err != nil {
		auditLog(trimmedID, "", http.StatusBadRequest, "invalid_plugin_id")
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的插件标识"})
		return
	}

	// 严格校验公开路由相对路径（不做宽松 path.Clean 折叠，避免路径穿越或尾斜杠歧义）
	candidatePath := "/" + rawRestPath
	if strings.HasPrefix(rawRestPath, "/") {
		candidatePath = rawRestPath
	}
	cleanPath, pathErr := pluginsdk.ValidatePublicRoutePath(candidatePath)
	if pathErr != nil {
		auditLog(trimmedID, "", http.StatusBadRequest, "invalid_path")
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "非法的公开回调路径"})
		return
	}

	mp := m.findPlugin(trimmedID)
	if mp == nil {
		auditLog(trimmedID, cleanPath, http.StatusNotFound, "plugin_not_found")
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "插件不存在"})
		return
	}

	mp.mu.RLock()
	manifest := mp.manifest
	grants := mp.grants
	state := mp.state
	enabled := mp.enabled
	uninstalled := mp.uninstalled
	rt := mp.runtime
	mp.mu.RUnlock()

	canonicalID := manifest.ID
	if uninstalled {
		auditLog(canonicalID, cleanPath, http.StatusNotFound, "plugin_uninstalled")
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "插件不存在"})
		return
	}

	// 权限与默认关闭门控：必须同时在 manifest 声明并获管理员授予 public:route，且插件未处于禁用态
	if !manifest.HasPermission(pluginsdk.PermPublicRoute) || !isPermissionInRecord(grants, pluginsdk.PermPublicRoute) {
		auditLog(canonicalID, cleanPath, http.StatusForbidden, "permission_denied")
		writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "插件未获公开回调路由授权"})
		return
	}
	if len(manifest.HTTPProxy.PublicRoutes) == 0 {
		auditLog(canonicalID, cleanPath, http.StatusForbidden, "public_routes_disabled")
		writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "插件未声明公开回调路由"})
		return
	}
	if !enabled {
		auditLog(canonicalID, cleanPath, http.StatusForbidden, "plugin_disabled")
		writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "插件已禁用"})
		return
	}
	if state != StateRunning || rt == nil || rt.Transport() == nil {
		auditLog(canonicalID, cleanPath, http.StatusServiceUnavailable, "plugin_not_ready")
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "插件未就绪"})
		return
	}

	// 精确命中已声明的公开路由与方法白名单（禁止前缀通配与方法越界）
	route, found := manifest.FindPublicRoute(cleanPath)
	if !found {
		auditLog(canonicalID, cleanPath, http.StatusNotFound, "route_not_found")
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "未声明的公开回调路由"})
		return
	}
	if !route.AllowsMethod(r.Method) {
		w.Header().Set("Allow", strings.Join(route.EffectiveMethods(), ", "))
		auditLog(canonicalID, cleanPath, http.StatusMethodNotAllowed, "method_not_allowed")
		writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "该公开回调路由不支持当前 HTTP 方法"})
		return
	}

	// 宿主边缘并发安全限流（不可关闭，按插件 + 路由 + 客户端 IP 维度）
	rpm, burst := route.EffectiveRateLimit()
	if m.publicRateLimiter != nil {
		if ok, retryAfter := m.publicRateLimiter.Allow(canonicalID, cleanPath, normClientIP, rpm, burst); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			auditLog(canonicalID, cleanPath, http.StatusTooManyRequests, "rate_limited")
			writeBridgeJSON(w, http.StatusTooManyRequests, pluginsdk.HostRateLimitErrorResponse{
				Success:    false,
				Code:       pluginsdk.HostErrorCodeRateLimited,
				Message:    "请求过于频繁，请稍后重试",
				RetryAfter: retryAfter,
			})
			return
		}
	}

	// 严格执行请求体字节上限（Content-Length 预检 + MaxBytesReader 流式硬限），超限直接 413 不触碰 UDS
	maxBytes := route.EffectiveMaxBodyBytes()
	if r.ContentLength > maxBytes {
		auditLog(canonicalID, cleanPath, http.StatusRequestEntityTooLarge, "body_too_large")
		writeBridgeJSON(w, http.StatusRequestEntityTooLarge, pluginsdk.APIResponse{
			Success: false,
			Message: fmt.Sprintf("请求体超过公开路由限制 (%d 字节)", maxBytes),
		})
		return
	}

	fwdCtx, cancel := context.WithTimeout(r.Context(), DefaultPublicRouteTimeout)
	defer cancel()
	fwdReq := r.WithContext(fwdCtx)

	var bodyTracker *limitedProxyBody
	if fwdReq.Body != nil {
		bodyTracker = &limitedProxyBody{
			rc:       http.MaxBytesReader(w, fwdReq.Body, maxBytes),
			maxBytes: maxBytes,
		}
		fwdReq.Body = bodyTracker
	}

	token := rt.Token()
	targetPath := "/_public" + cleanPath
	rawQuery := ""
	if r.URL != nil {
		rawQuery = r.URL.RawQuery
	}

	var responseStatus int
	proxy := &httputil.ReverseProxy{
		Transport: rt.Transport(),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "plugin"
			pr.Out.URL.Path = targetPath
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = rawQuery
			pr.Out.Host = "plugin"

			rebuildPublicInboundHeaders(pr.Out.Header, pr.In.Header, route.AllowedHeaders, token, canonicalID, normClientIP, traceID)
		},
		ModifyResponse: func(resp *http.Response) error {
			if bodyTracker != nil && bodyTracker.exceeded.Load() {
				_ = resp.Body.Close()
				return &http.MaxBytesError{Limit: maxBytes}
			}
			hardenPublicResponseHeaders(resp.Header)
			responseStatus = resp.StatusCode
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
			var maxErr *http.MaxBytesError
			if (bodyTracker != nil && bodyTracker.exceeded.Load()) || errors.As(proxyErr, &maxErr) {
				responseStatus = http.StatusRequestEntityTooLarge
				auditLog(canonicalID, cleanPath, http.StatusRequestEntityTooLarge, "body_too_large")
				writeBridgeJSON(rw, http.StatusRequestEntityTooLarge, pluginsdk.APIResponse{
					Success: false,
					Message: fmt.Sprintf("请求体超过公开路由限制 (%d 字节)", maxBytes),
				})
				return
			}
			if errors.Is(proxyErr, context.DeadlineExceeded) || errors.Is(fwdCtx.Err(), context.DeadlineExceeded) {
				responseStatus = http.StatusGatewayTimeout
				auditLog(canonicalID, cleanPath, http.StatusGatewayTimeout, "upstream_timeout")
				writeBridgeJSON(rw, http.StatusGatewayTimeout, pluginsdk.APIResponse{
					Success: false,
					Message: "公开回调处理超时",
				})
				return
			}
			responseStatus = http.StatusBadGateway
			auditLog(canonicalID, cleanPath, http.StatusBadGateway, "upstream_error")
			writeBridgeJSON(rw, http.StatusBadGateway, pluginsdk.APIResponse{
				Success: false,
				Message: "公开回调转发失败",
			})
		},
	}

	proxy.ServeHTTP(w, fwdReq)
	if responseStatus != 0 && responseStatus != http.StatusRequestEntityTooLarge && responseStatus != http.StatusGatewayTimeout && responseStatus != http.StatusBadGateway {
		auditLog(canonicalID, cleanPath, responseStatus, "forwarded")
	}
}

// rebuildPublicInboundHeaders 采用严格白名单重建发往插件 UDS 的请求头：
// 彻底清空客户端所有原始头（包括 Cookie / Authorization / X-Api-Key / X-Auth-* / X-User-* / X-Plugin-* / X-MP-* / X-Forwarded-* / Host），
// 仅保留必要基础头与 Manifest allowed_headers 中经二次校验合法的自定义头，再由宿主权威覆写内部与来源元信息头。
func rebuildPublicInboundHeaders(out, in http.Header, allowedHeaders []string, token, pluginID, clientIP, traceID string) {
	for k := range out {
		delete(out, k)
	}

	for _, baseKey := range publicRouteBaseAllowedHeaders {
		canon := textproto.CanonicalMIMEHeaderKey(baseKey)
		if vals := in.Values(canon); len(vals) > 0 {
			copyBoundedHeaderValues(out, canon, vals)
		}
	}

	for _, rawAllowed := range allowedHeaders {
		canon, err := pluginsdk.ValidatePublicRouteAllowedHeader(rawAllowed)
		if err != nil {
			continue
		}
		if vals := in.Values(canon); len(vals) > 0 {
			copyBoundedHeaderValues(out, canon, vals)
		}
	}

	// 宿主权威覆盖写入内部 Scoped Token 与公开来源元信息头（绝不被客户端伪造值干扰）
	out.Set(pluginsdk.HeaderPluginToken, token)
	out.Set(pluginsdk.HeaderMPPluginToken, token)
	out.Set(pluginsdk.HeaderPublicRoute, "true")
	out.Set(pluginsdk.HeaderClientIP, clientIP)
	out.Set(pluginsdk.HeaderPluginID, pluginID)
	if traceID != "" {
		out.Set(pluginsdk.HeaderTraceID, traceID)
	}
}

func copyBoundedHeaderValues(dst http.Header, canonKey string, vals []string) {
	copied := 0
	for _, v := range vals {
		if copied >= maxPublicForwardedHeaderValues {
			break
		}
		if len(v) > maxPublicForwardedHeaderLen {
			continue
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			continue
		}
		dst.Add(canonKey, v)
		copied++
	}
}

func hardenPublicResponseHeaders(h http.Header) {
	hardenProxyResponseHeaders(h)
	h.Del(pluginsdk.HeaderPluginToken)
	h.Del(pluginsdk.HeaderMPPluginToken)
	h.Del(pluginsdk.HeaderPublicRoute)
}
