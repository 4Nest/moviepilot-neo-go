package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Plugin 是外挂 Go 插件必须实现的极简核心接口。
type Plugin interface {
	Manifest() Manifest
	Init(ctx context.Context, host *HostClient, req InitRequest) (*InitResponse, error)
	HandleAction(ctx context.Context, req *ActionRequest) *ActionResponse
	Stop(ctx context.Context) error
}

// UISchemaPlugin 可选实现：返回标准声明式 JSON UI Schema。
type UISchemaPlugin interface {
	UISchema(ctx context.Context) (*UISchema, error)
}

// AuthInterceptPlugin 可选实现：同步拦截 Emby/第三方登录（宿主强制 800ms 硬超时与超管豁免）。
type AuthInterceptPlugin interface {
	OnAuthIntercept(ctx context.Context, req AuthInterceptRequest) (HookResponse, error)
}

// SubscribeInterceptPlugin 可选实现：同步拦截普通用户订阅求片（宿主强制 800ms 硬超时）。
type SubscribeInterceptPlugin interface {
	OnSubscribeIntercept(ctx context.Context, req SubscribeInterceptRequest) (HookResponse, error)
}

// TransferRenamePlugin 可选实现：同步链式拦截/改写媒体整理重命名结果（支持模板组覆盖、字段分隔符与词替换，宿主 800ms 硬超时熔断）。
type TransferRenamePlugin interface {
	OnTransferRename(ctx context.Context, req TransferRenameRequest) (TransferRenameResponse, error)
}

// EpisodeRemapPlugin 可选实现：同步批量修正搜索、RSS、订阅与整理链路中的剧集季集映射。
type EpisodeRemapPlugin interface {
	OnEpisodeRemap(ctx context.Context, req EpisodeRemapRequest) (EpisodeRemapResponse, error)
}

// SubscribeCompletionCheckPlugin 可选实现：在订阅即将标记完成并归档前进行同步链式完成否决检查。
type SubscribeCompletionCheckPlugin interface {
	OnSubscribeCompletionCheck(ctx context.Context, req SubscribeCompletionCheckRequest) (SubscribeCompletionCheckResponse, error)
}

// SubscribeEpisodesRefreshPlugin 可选实现：在宿主刷新订阅总集数时参与同步链式总集数覆写。
type SubscribeEpisodesRefreshPlugin interface {
	OnSubscribeEpisodesRefresh(ctx context.Context, req SubscribeEpisodesRefreshRequest) (SubscribeEpisodesRefreshResponse, error)
}

// ResourceSelectionPlugin 可选实现：在订阅候选资源准入阶段进行同步链式过滤与重排。
type ResourceSelectionPlugin interface {
	OnResourceSelection(ctx context.Context, req ResourceSelectionRequest) (ResourceSelectionResponse, error)
}

// ResourceSubmitPlugin 可选实现：在向下载器实际提交单个种子之前进行同步链式提交拦截。
type ResourceSubmitPlugin interface {
	OnResourceSubmit(ctx context.Context, req ResourceSubmitRequest) (ResourceSubmitResponse, error)
}

// ResourceDownloadPlugin 可选实现：在下载提交通过 resource.submit 后、正式触发下载前执行同步链式回调。
type ResourceDownloadPlugin interface {
	OnResourceDownload(ctx context.Context, req ResourceDownloadRequest) (ResourceDownloadResponse, error)
}

// TransferInterceptPlugin 可选实现：在执行实际本地/云盘/STRM 转移之前执行同步链式整理拦截或旧目标预清理。
type TransferInterceptPlugin interface {
	OnTransferIntercept(ctx context.Context, req TransferInterceptRequest) (TransferInterceptResponse, error)
}

// PluginDataResetPlugin 可选实现：在宿主清空本插件数据前接收同步前置回调以恢复托管状态或收尾。
type PluginDataResetPlugin interface {
	OnPluginDataReset(ctx context.Context, req PluginDataResetRequest) (PluginDataResetResponse, error)
}

// MediaRecognizeConvertPlugin 可选实现：同步响应宿主派发的插件动态 MediaSource 跨源身份转换请求（对齐 V3 MediaRecognizeConvert）。
// 插件在 manifest.yaml 的 hooks 中声明 media.recognize_convert 后，宿主按确定性顺序派发非内置来源转换请求；
// 宿主内置来源（tmdb/imdb/douban/tvdb/bangumi/anilist 等）严禁被插件覆盖或劫持。
type MediaRecognizeConvertPlugin interface {
	OnMediaRecognizeConvert(ctx context.Context, req MediaRecognizeConvertRequest) (MediaRecognizeConvertResponse, error)
}

// EventPlugin 可选实现：处理宿主派发的异步事件（如 transfer.complete、message.action）。
type EventPlugin interface {
	OnEvent(ctx context.Context, ev PluginEvent) error
}

// CronPlugin 可选实现：执行宿主触发的定时巡检任务。
type CronPlugin interface {
	OnCron(ctx context.Context, jobID string) error
}

// RuntimeStatusPlugin 可选实现：向宿主心跳汇报最新启用态、侧栏与动态 Cron。
type RuntimeStatusPlugin interface {
	RuntimeStatus(ctx context.Context) (enabled bool, nav []SidebarNavItem, crons []CronJobSpec)
}

// HTTPProxyPlugin 可选实现：接管宿主 UDS 透明代理透传的原始 HTTP 请求（支持 Multipart 流式上传、二进制下载等）。
// 宿主已剥离 /_proxy 前缀并完成身份头清洗与响应安全头加固。
type HTTPProxyPlugin interface {
	ServeProxyHTTP(w http.ResponseWriter, r *http.Request)
}

// PublicRoutePlugin 可选实现：接管宿主 UDS /_public/{path} 透传的公开 Webhook 回调请求。
// 与 HTTPProxyPlugin（/_proxy/*）和 HandleAction（/action/*）严格路径隔离，防止受保护管理接口误暴露给公网；
// 宿主已完成敏感头剥离、自定义 allowed_headers 透传、X-MP-Public-Route/X-MP-Client-IP/X-MP-Plugin-ID 覆写、请求体上限与限流校验，
// 插件须在此处理器中自行校验自定义鉴权头或签名与查询参数。
type PublicRoutePlugin interface {
	ServePublicHTTP(w http.ResponseWriter, r *http.Request)
}

// IsPublicRouteRequest 判断当前入站请求是否来自宿主公开回调路由入口（X-MP-Public-Route: true）。
func IsPublicRouteRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get(HeaderPublicRoute)), "true")
}

// PublicRouteClientIP 提取宿主注入的公开回调来源客户端 IP（X-MP-Client-IP）。
func PublicRouteClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.Header.Get(HeaderClientIP))
}

type callDepthCtxKey struct{}

// WithCallDepth 在 ctx 中附带当前跨插件调用深度（供插件内部继续调用 HostClient.CallPlugin 时自动透传）。
func WithCallDepth(ctx context.Context, depth int) context.Context {
	return context.WithValue(ctx, callDepthCtxKey{}, depth)
}

// CallDepthFromContext 提取 ctx 中的跨插件调用深度。
func CallDepthFromContext(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	if v, ok := ctx.Value(callDepthCtxKey{}).(int); ok && v > 0 {
		return v
	}
	return 0
}

// ActionRequest 封装从宿主 /api/v1/plugin/{id}/action/{path} 或跨插件 RPC 透传过来的业务动作请求。
type ActionRequest struct {
	Method       string
	Action       string // 规范化后的子路径，始终以 "/" 开头，如 "/overview"、"/dry-run"
	Query        map[string]string
	Body         []byte
	Actor        string
	Role         string // admin | user
	IsSuperuser  bool
	TraceID      string
	CallerPlugin string // 跨插件 RPC 调用时由宿主注入的调用方插件 ID
	CallDepth    int    // 跨插件调用深度（1~4）
}

// DecodeJSON 将请求体解码为目标 Go 结构体或 map。
func (r *ActionRequest) DecodeJSON(dst any) error {
	if r == nil || len(r.Body) == 0 {
		return nil
	}
	return json.Unmarshal(r.Body, dst)
}

// ActionResponse 封装插件动作的 HTTP 响应。
type ActionResponse struct {
	StatusCode  int
	ContentType string
	Body        []byte
}

// OK 返回标准 {success: true, message, data} 200 JSON 响应。
func OK(data any, message ...string) *ActionResponse {
	msg := ""
	if len(message) > 0 {
		msg = message[0]
	}
	return JSON(http.StatusOK, APIResponse{
		Success: true,
		Message: msg,
		Data:    data,
	})
}

// Fail 返回标准 {success: false, message, data} 200 JSON 响应（兼容 MoviePilot 前端约定）。
func Fail(message string, data ...any) *ActionResponse {
	var d any
	if len(data) > 0 {
		d = data[0]
	}
	return JSON(http.StatusOK, APIResponse{
		Success: false,
		Message: message,
		Data:    d,
	})
}

// JSON 返回指定 HTTP 状态码的 JSON 响应。
func JSON(status int, payload any) *ActionResponse {
	raw, err := json.Marshal(payload)
	if err != nil {
		return &ActionResponse{
			StatusCode:  http.StatusInternalServerError,
			ContentType: "application/json; charset=utf-8",
			Body:        []byte(`{"success":false,"message":"序列化响应失败"}`),
		}
	}
	return &ActionResponse{
		StatusCode:  status,
		ContentType: "application/json; charset=utf-8",
		Body:        raw,
	}
}

// ServeOptions 允许在单元测试或自定义场景中显式指定运行参数。
type ServeOptions struct {
	PluginID     string
	PluginSocket string
	HostSocket   string
	HostToken    string
	ParentWatch  string    // 仅当值为 "stdin" 时监听 Stdin EOF 自动优雅退出
	Stdin        io.Reader // 测试可注入自定义 reader；为空时使用 os.Stdin
}

// Serve 是插件 main() 的一行启动入口：读取宿主注入的环境变量，在 Unix Socket 上提供双向服务。
func Serve(p Plugin) error {
	opts := ServeOptions{
		PluginID:     strings.TrimSpace(os.Getenv(EnvPluginID)),
		PluginSocket: strings.TrimSpace(os.Getenv(EnvPluginSocket)),
		HostSocket:   strings.TrimSpace(os.Getenv(EnvHostSocket)),
		HostToken:    strings.TrimSpace(os.Getenv(EnvHostToken)),
		ParentWatch:  strings.TrimSpace(os.Getenv(EnvParentWatch)),
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return ServeWithOptions(ctx, opts, p)
}

// ServeWithOptions 启动插件 Unix Socket 服务端，直到 ctx 被取消、收到 /_internal/stop 或父进程 stdin 关闭（需启用 MP_PARENT_WATCH=stdin）。
func ServeWithOptions(parentCtx context.Context, opts ServeOptions, p Plugin) error {
	if p == nil {
		return errors.New("插件实例不能为空")
	}
	if opts.PluginSocket == "" {
		return fmt.Errorf("缺少插件监听 Socket（环境变量 %s）", EnvPluginSocket)
	}
	if err := os.MkdirAll(filepath.Dir(opts.PluginSocket), 0o700); err != nil {
		return fmt.Errorf("创建插件 Socket 目录失败: %w", err)
	}
	_ = os.Remove(opts.PluginSocket)

	listener, err := net.Listen("unix", opts.PluginSocket)
	if err != nil {
		return fmt.Errorf("监听插件 Unix Socket 失败 (%s): %w", opts.PluginSocket, err)
	}
	_ = os.Chmod(opts.PluginSocket, 0o600)
	defer func() {
		_ = listener.Close()
		_ = os.Remove(opts.PluginSocket)
	}()

	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	// 孤儿进程第一层保险：仅当显式注入 MP_PARENT_WATCH=stdin 时监听 stdin EOF，宿主被 kill -9 后 ≤1s 优雅退出。
	// 未设置开关时绝不监听 stdin，避免手工调试或 stdin=/dev/null 时插件自杀。
	if strings.EqualFold(strings.TrimSpace(opts.ParentWatch), "stdin") {
		stdinReader := opts.Stdin
		if stdinReader == nil {
			stdinReader = os.Stdin
		}
		go func() {
			buf := make([]byte, 256)
			for {
				_, readErr := stdinReader.Read(buf)
				if readErr != nil {
					cancel()
					return
				}
			}
		}()
	}

	var stopOnce sync.Once
	callStopOnce := func(stopCtx context.Context) {
		stopOnce.Do(func() {
			_ = p.Stop(stopCtx)
		})
	}

	hostClient := NewHostClient(opts.HostSocket, opts.HostToken)
	startedAt := time.Now()
	manifest := p.Manifest()
	manifest.Normalize()

	mux := http.NewServeMux()

	// 宿主内部控制与代理端点校验 Scoped Token（兼容 X-Plugin-Token 与 X-MP-Plugin-Token）
	requireToken := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if opts.HostToken != "" {
				tok := r.Header.Get(HeaderPluginToken)
				if tok == "" {
					tok = r.Header.Get(HeaderMPPluginToken)
				}
				if tok != opts.HostToken {
					writeJSON(w, http.StatusUnauthorized, APIResponse{Success: false, Message: "无效的插件访问令牌"})
					return
				}
			}
			next(w, r)
		}
	}

	mux.HandleFunc("/_internal/init", requireToken(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		var req InitRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		resp, err := p.Init(r.Context(), hostClient, req)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if resp == nil {
			resp = &InitResponse{OK: true, Enabled: true}
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.HandleFunc("/_internal/health", requireToken(func(w http.ResponseWriter, r *http.Request) {
		apiVer := manifest.APIVersion
		if apiVer == 0 {
			apiVer = CurrentAPIVersion
		}
		resp := HealthResponse{
			OK:         true,
			PluginID:   manifest.ID,
			Version:    manifest.Version,
			APIVersion: apiVer,
			Enabled:    true,
			UptimeSec:  int64(time.Since(startedAt).Seconds()),
			SidebarNav: manifest.SidebarNav,
			CronJobs:   manifest.CronJobs,
		}
		if sp, ok := p.(RuntimeStatusPlugin); ok {
			enabled, nav, crons := sp.RuntimeStatus(r.Context())
			resp.Enabled = enabled
			resp.SidebarNav = nav
			resp.CronJobs = crons
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.HandleFunc("/_internal/stop", requireToken(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		callStopOnce(r.Context())
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "stopping"})
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		go cancel()
	}))

	mux.HandleFunc("/_internal/ui-schema", requireToken(func(w http.ResponseWriter, r *http.Request) {
		if up, ok := p.(UISchemaPlugin); ok {
			schema, err := up.UISchema(r.Context())
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, APIResponse{Success: false, Message: err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, schema)
			return
		}
		writeJSON(w, http.StatusOK, &UISchema{
			SchemaVersion: UISchemaVersion,
			PluginID:      manifest.ID,
			Title:         manifest.Name,
			Subtitle:      manifest.Description,
			RenderMode:    manifest.UI.Mode,
			ESMEntry:      manifest.UI.ESMEntry,
		})
	}))

	mux.HandleFunc("/_internal/hook/auth", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var req AuthInterceptRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		// 纵深防御：即使宿主已豁免超管，插件 SDK 再次守卫超管放行。
		if req.IsSuperuser {
			writeJSON(w, http.StatusOK, HookResponse{Allow: true})
			return
		}
		if hp, ok := p.(AuthInterceptPlugin); ok {
			res, err := hp.OnAuthIntercept(r.Context(), req)
			if err != nil {
				writeJSON(w, http.StatusOK, HookResponse{Allow: true, Reason: err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, HookResponse{Allow: true})
	}))

	mux.HandleFunc("/_internal/hook/subscribe", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var req SubscribeInterceptRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if hp, ok := p.(SubscribeInterceptPlugin); ok {
			res, err := hp.OnSubscribeIntercept(r.Context(), req)
			if err != nil {
				writeJSON(w, http.StatusOK, HookResponse{Allow: true, Reason: err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, HookResponse{Allow: true})
	}))

	mux.HandleFunc("/_internal/hook/transfer-rename", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var req TransferRenameRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if hp, ok := p.(TransferRenamePlugin); ok {
			res, err := hp.OnTransferRename(r.Context(), req)
			if err != nil {
				writeJSON(w, http.StatusOK, TransferRenameResponse{Updated: false})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, TransferRenameResponse{Updated: false})
	}))

	mux.HandleFunc("/_internal/hook/episode-remap", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var req EpisodeRemapRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if hp, ok := p.(EpisodeRemapPlugin); ok {
			res, err := hp.OnEpisodeRemap(r.Context(), req)
			if err != nil {
				writeJSON(w, http.StatusOK, EpisodeRemapResponse{})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, EpisodeRemapResponse{})
	}))

	mux.HandleFunc("/_internal/hook/subscribe-completion-check", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var req SubscribeCompletionCheckRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if hp, ok := p.(SubscribeCompletionCheckPlugin); ok {
			res, err := hp.OnSubscribeCompletionCheck(r.Context(), req)
			if err != nil {
				writeJSON(w, http.StatusOK, SubscribeCompletionCheckResponse{Cancel: false})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, SubscribeCompletionCheckResponse{Cancel: false})
	}))

	mux.HandleFunc("/_internal/hook/subscribe-episodes-refresh", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var req SubscribeEpisodesRefreshRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if hp, ok := p.(SubscribeEpisodesRefreshPlugin); ok {
			res, err := hp.OnSubscribeEpisodesRefresh(r.Context(), req)
			if err != nil {
				writeJSON(w, http.StatusOK, SubscribeEpisodesRefreshResponse{})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, SubscribeEpisodesRefreshResponse{})
	}))

	mux.HandleFunc("/_internal/hook/resource-selection", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var req ResourceSelectionRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if hp, ok := p.(ResourceSelectionPlugin); ok {
			res, err := hp.OnResourceSelection(r.Context(), req)
			if err != nil {
				writeJSON(w, http.StatusOK, ResourceSelectionResponse{})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, ResourceSelectionResponse{})
	}))

	mux.HandleFunc("/_internal/hook/resource-submit", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var req ResourceSubmitRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if hp, ok := p.(ResourceSubmitPlugin); ok {
			res, err := hp.OnResourceSubmit(r.Context(), req)
			if err != nil {
				writeJSON(w, http.StatusOK, ResourceSubmitResponse{Cancel: false})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, ResourceSubmitResponse{Cancel: false})
	}))

	mux.HandleFunc("/_internal/hook/resource-download", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var req ResourceDownloadRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if hp, ok := p.(ResourceDownloadPlugin); ok {
			res, err := hp.OnResourceDownload(r.Context(), req)
			if err != nil {
				writeJSON(w, http.StatusOK, ResourceDownloadResponse{Cancel: false})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, ResourceDownloadResponse{Cancel: false})
	}))

	mux.HandleFunc("/_internal/hook/transfer-intercept", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var req TransferInterceptRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if hp, ok := p.(TransferInterceptPlugin); ok {
			res, err := hp.OnTransferIntercept(r.Context(), req)
			if err != nil {
				writeJSON(w, http.StatusOK, TransferInterceptResponse{Cancel: false})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, TransferInterceptResponse{Cancel: false})
	}))

	mux.HandleFunc("/_internal/hook/plugin-data-reset", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var req PluginDataResetRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if hp, ok := p.(PluginDataResetPlugin); ok {
			res, err := hp.OnPluginDataReset(r.Context(), req)
			if err != nil {
				writeJSON(w, http.StatusOK, PluginDataResetResponse{OK: false, Message: err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, PluginDataResetResponse{OK: true})
	}))

	mux.HandleFunc("/_internal/hook/media-recognize-convert", requireToken(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		var req MediaRecognizeConvertRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		hookCtx := r.Context()
		trace := ParseMediaConvertTraceHeaders(r.Header.Get(HeaderMediaConvertDepth), r.Header.Get(HeaderMediaConvertTrail))
		if trace.Depth > 0 || len(trace.VisitedSources) > 0 || len(trace.VisitedPlugins) > 0 {
			hookCtx = WithMediaConvertTrace(hookCtx, trace)
		}
		if hp, ok := p.(MediaRecognizeConvertPlugin); ok {
			res, err := hp.OnMediaRecognizeConvert(hookCtx, req)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, APIResponse{Success: false, Message: err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeJSON(w, http.StatusOK, MediaRecognizeConvertResponse{Matched: false})
	}))

	mux.HandleFunc("/_internal/event", requireToken(func(w http.ResponseWriter, r *http.Request) {
		var ev PluginEvent
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&ev); err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if ep, ok := p.(EventPlugin); ok {
			if err := ep.OnEvent(r.Context(), ev); err != nil {
				writeJSON(w, http.StatusInternalServerError, APIResponse{Success: false, Message: err.Error()})
				return
			}
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true})
	}))

	mux.HandleFunc("/_internal/cron/", requireToken(func(w http.ResponseWriter, r *http.Request) {
		jobID := strings.TrimPrefix(r.URL.Path, "/_internal/cron/")
		if cp, ok := p.(CronPlugin); ok {
			if err := cp.OnCron(r.Context(), jobID); err != nil {
				writeJSON(w, http.StatusInternalServerError, APIResponse{Success: false, Message: err.Error()})
				return
			}
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true})
	}))

	// 插件透明 HTTP 代理入口（/_proxy/*，流式支持 Multipart 上传与二进制下载）
	proxyHandler := requireToken(func(w http.ResponseWriter, r *http.Request) {
		hp, ok := p.(HTTPProxyPlugin)
		if !ok {
			writeJSON(w, http.StatusNotFound, APIResponse{Success: false, Message: "插件未实现 HTTP 透明代理处理器"})
			return
		}
		reqCopy := r.Clone(r.Context())
		trimmed := strings.TrimPrefix(r.URL.Path, "/_proxy")
		if trimmed == "" || !strings.HasPrefix(trimmed, "/") {
			trimmed = "/" + strings.TrimPrefix(trimmed, "/")
		}
		reqCopy.URL.Path = trimmed
		if reqCopy.URL.RawPath != "" {
			rawTrimmed := strings.TrimPrefix(reqCopy.URL.RawPath, "/_proxy")
			if rawTrimmed == "" || !strings.HasPrefix(rawTrimmed, "/") {
				rawTrimmed = "/" + strings.TrimPrefix(rawTrimmed, "/")
			}
			reqCopy.URL.RawPath = rawTrimmed
		}
		hp.ServeProxyHTTP(w, reqCopy)
	})
	mux.HandleFunc("/_proxy", proxyHandler)
	mux.HandleFunc("/_proxy/", proxyHandler)

	// 公开 Webhook 回调入口（/_public/{path}，与 /_proxy/* 和 /action/* 彻底隔离）
	publicHandler := requireToken(func(w http.ResponseWriter, r *http.Request) {
		pp, ok := p.(PublicRoutePlugin)
		if !ok {
			writeJSON(w, http.StatusNotFound, APIResponse{Success: false, Message: "插件未实现公开回调路由处理器"})
			return
		}
		reqCopy := r.Clone(r.Context())
		trimmed := strings.TrimPrefix(r.URL.Path, "/_public")
		if trimmed == "" || !strings.HasPrefix(trimmed, "/") {
			trimmed = "/" + strings.TrimPrefix(trimmed, "/")
		}
		reqCopy.URL.Path = trimmed
		if reqCopy.URL.RawPath != "" {
			rawTrimmed := strings.TrimPrefix(reqCopy.URL.RawPath, "/_public")
			if rawTrimmed == "" || !strings.HasPrefix(rawTrimmed, "/") {
				rawTrimmed = "/" + strings.TrimPrefix(rawTrimmed, "/")
			}
			reqCopy.URL.RawPath = rawTrimmed
		}
		pp.ServePublicHTTP(w, reqCopy)
	})
	mux.HandleFunc("/_public/", publicHandler)

	mux.HandleFunc("/action/", requireToken(func(w http.ResponseWriter, r *http.Request) {
		rawEscaped := r.URL.EscapedPath()
		lowEscaped := strings.ToLower(rawEscaped)
		if !strings.HasPrefix(r.URL.Path, "/action/") ||
			strings.Contains(lowEscaped, "%2e") ||
			strings.Contains(lowEscaped, "%2f") ||
			strings.Contains(lowEscaped, "%5c") ||
			strings.Contains(r.URL.Path, "..") ||
			strings.Contains(r.URL.Path, "\\") {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "非法的插件动作路径"})
			return
		}
		actionPath := "/" + strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/action"), "/")
		lowerAct := strings.ToLower(actionPath)
		if lowerAct == "/_internal" || strings.HasPrefix(lowerAct, "/_internal/") ||
			lowerAct == "/_proxy" || strings.HasPrefix(lowerAct, "/_proxy/") {
			writeJSON(w, http.StatusForbidden, APIResponse{Success: false, Message: "禁止经动作代理访问内部控制端点"})
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
			return
		}
		q := make(map[string]string, len(r.URL.Query()))
		for k, vals := range r.URL.Query() {
			if len(vals) > 0 {
				q[k] = vals[0]
			}
		}
		callDepth := 0
		if rawDepth := strings.TrimSpace(r.Header.Get(HeaderCallDepth)); rawDepth != "" {
			if d, convErr := strconv.Atoi(rawDepth); convErr == nil && d > 0 {
				callDepth = d
			}
		}
		areq := &ActionRequest{
			Method:       r.Method,
			Action:       actionPath,
			Query:        q,
			Body:         body,
			Actor:        r.Header.Get(HeaderActor),
			Role:         r.Header.Get(HeaderRole),
			IsSuperuser:  strings.EqualFold(r.Header.Get(HeaderIsSuperuser), "true"),
			TraceID:      r.Header.Get(HeaderTraceID),
			CallerPlugin: r.Header.Get(HeaderCallerPlugin),
			CallDepth:    callDepth,
		}
		actCtx := r.Context()
		if callDepth > 0 {
			actCtx = WithCallDepth(actCtx, callDepth)
		}
		aresp := p.HandleAction(actCtx, areq)
		if aresp == nil {
			writeJSON(w, http.StatusNotFound, APIResponse{Success: false, Message: "未找到对应的插件动作: " + actionPath})
			return
		}
		ct := aresp.ContentType
		if ct == "" {
			ct = "application/json; charset=utf-8"
		}
		code := aresp.StatusCode
		if code == 0 {
			code = http.StatusOK
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(code)
		_, _ = w.Write(aresp.Body)
	}))

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
		defer shutCancel()
		srv.SetKeepAlivesEnabled(false)
		callStopOnce(shutCtx)
		if err := srv.Shutdown(shutCtx); err != nil {
			_ = srv.Close()
		}
		return <-errCh
	case err := <-errCh:
		return err
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
