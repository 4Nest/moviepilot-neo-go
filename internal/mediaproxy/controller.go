package mediaproxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// ControllerDeps 定义 Neo-Warp 独立端口控制器所需的 L0/L1 窄接口依赖。
type ControllerDeps struct {
	SigningSecret string
	CloudResolver domain.CloudLinkResolver
	StrmStore     domain.StrmMetaStore
	MediaReader   domain.MediaServerReader
	CacheRegistry *cache.Registry
	Logger        *slog.Logger
	PlayHealHook  func(ctx context.Context, rec *domain.StrmRecord) (*domain.StrmRecord, error)
}

// Controller 管理独立监听端口的 Neo-Warp Emby/Jellyfin 302 反代生命周期，
// 支持 bind-new-before-stop-old 原子热重载：新地址绑定或参数校验失败时绝不中断旧运行实例。
type Controller struct {
	opMu          sync.Mutex // 串行化 Start / Stop 生命周期变更，不阻塞 Status / Metrics 只读快照
	mu            sync.Mutex
	proxy         *Proxy
	unregCaches   func()
	server        *http.Server
	listener      net.Listener
	serveDone     chan struct{}
	configuredRaw string
	listenAddr    string
	running       bool
	serverType    string
	upstreamURL   string
	deps          ControllerDeps
}

// NewController 创建支持原子切换的 Neo-Warp 反代控制器。
func NewController(deps ControllerDeps) *Controller {
	return &Controller{deps: deps}
}

// Status 返回当前运行状态快照。
func (c *Controller) Status() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]any{
		"running":      c.running,
		"listen_addr":  c.listenAddr,
		"server_type":  c.serverType,
		"upstream_url": SanitizeUpstreamURL(c.upstreamURL),
	}
}

// Metrics 返回当前运行反代实例的指标快照。
func (c *Controller) Metrics() MetricsSnapshot {
	c.mu.Lock()
	p := c.proxy
	c.mu.Unlock()
	if p == nil {
		return MetricsSnapshot{}
	}
	return p.Metrics()
}

// InvalidateStrmCache 转发 STRM 缓存失效事件至当前运行中的 Neo-Warp 反代实例，
// 清理对应 MediaSource 映射与直链缓存（供 L4 监听 EventStrmUpdated / EventStrmDeleted 调用）。
func (c *Controller) InvalidateStrmCache(strmPath, cloudPath, pickCode string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	p := c.proxy
	c.mu.Unlock()
	if p != nil {
		p.InvalidateStrmCache(strmPath, cloudPath, pickCode)
	}
}

// Start 启动或原子热重载 Neo-Warp 反代：
// 1. 先完整校验全部配置参数并构造新 Proxy（失败则旧实例毫发无损）；
// 2. 若未运行或新监听地址与当前运行地址不同，先 net.Listen 绑定新端口，成功后才切换并关闭旧 listener；
// 3. 若新监听地址与当前运行地址完全相同，则在全部配置校验通过后平滑重启同端口实例。
func (c *Controller) Start(ctx context.Context, cfg Config) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()

	if err := ValidateConfig(cfg, true, true); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.ServerType) == "" {
		cfg.ServerType = "emby"
	}
	if cfg.SigningSecret == "" {
		cfg.SigningSecret = c.deps.SigningSecret
	}
	if cfg.CloudResolver == nil {
		cfg.CloudResolver = c.deps.CloudResolver
	}
	if cfg.StrmStore == nil {
		cfg.StrmStore = c.deps.StrmStore
	}
	if cfg.MediaReader == nil {
		cfg.MediaReader = c.deps.MediaReader
	}
	if cfg.Logger == nil {
		cfg.Logger = c.deps.Logger
	}
	if cfg.PlayHealHook == nil {
		cfg.PlayHealHook = c.deps.PlayHealHook
	}
	cfg.Enabled = true

	newProxy, err := NewProxy(cfg)
	if err != nil {
		return err
	}

	c.mu.Lock()
	wasRunning := c.running
	oldConfigured := c.configuredRaw
	oldActual := c.listenAddr
	c.mu.Unlock()

	sameAddr := wasRunning && isSameListenEndpoint(oldConfigured, oldActual, cfg.ListenAddr)

	var newLn net.Listener
	if !sameAddr {
		// bind-new-before-stop-old：先绑定新端口，失败直接返回且绝不停止旧实例
		newLn, err = net.Listen("tcp", cfg.ListenAddr)
		if err != nil {
			newProxy.Close()
			return fmt.Errorf("Neo-Warp 监听 %s 失败: %w", cfg.ListenAddr, err)
		}
		_ = c.stopLocked(ctx)
	} else {
		// 同端口平滑重启：配置与 NewProxy 已 100% 校验无误后再释放旧端口并重绑
		_ = c.stopLocked(ctx)
		newLn, err = net.Listen("tcp", cfg.ListenAddr)
		if err != nil {
			newProxy.Close()
			return fmt.Errorf("Neo-Warp 监听 %s 失败: %w", cfg.ListenAddr, err)
		}
	}

	srv := &http.Server{
		Handler:           newProxy,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	done := make(chan struct{})

	unregCaches := newProxy.RegisterCaches(c.deps.CacheRegistry)

	c.mu.Lock()
	c.proxy = newProxy
	c.unregCaches = unregCaches
	c.server = srv
	c.listener = newLn
	c.serveDone = done
	c.configuredRaw = strings.TrimSpace(cfg.ListenAddr)
	c.listenAddr = newLn.Addr().String()
	c.serverType = cfg.ServerType
	c.upstreamURL = cfg.UpstreamURL
	c.running = true
	c.mu.Unlock()

	if c.deps.Logger != nil {
		c.deps.Logger.Info("Neo-Warp 302 反代已启动",
			"listen_addr", newLn.Addr().String(),
			"server_type", cfg.ServerType,
			"upstream_url", SanitizeUpstreamURL(cfg.UpstreamURL),
		)
	}

	go func() {
		defer close(done)
		serveErr := srv.Serve(newLn)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && !errors.Is(serveErr, net.ErrClosed) && c.deps.Logger != nil {
			c.deps.Logger.Error("Neo-Warp 反代服务异常退出", "error", serveErr.Error())
		}
		c.mu.Lock()
		if c.server == srv {
			c.running = false
		}
		c.mu.Unlock()
	}()
	return nil
}

// Stop 优雅停止当前正在运行的 Neo-Warp 反代实例。
func (c *Controller) Stop(ctx context.Context) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	return c.stopLocked(ctx)
}

func (c *Controller) stopLocked(ctx context.Context) error {
	c.mu.Lock()
	srv := c.server
	p := c.proxy
	unregCaches := c.unregCaches
	ln := c.listener
	done := c.serveDone
	c.server = nil
	c.proxy = nil
	c.unregCaches = nil
	c.listener = nil
	c.serveDone = nil
	c.running = false
	c.mu.Unlock()

	if unregCaches != nil {
		unregCaches()
	}

	var errs []error
	if srv != nil {
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
			errs = append(errs, err)
		}
	}
	if ln != nil {
		_ = ln.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	if p != nil {
		p.Close()
	}
	return errors.Join(errs...)
}

// IsSameListenEndpoint 判断新监听地址是否与当前运行地址指向同一 TCP 端点（排除 :0 随机端口）。
func IsSameListenEndpoint(oldConfigured, oldActual, newAddr string) bool {
	return isSameListenEndpoint(oldConfigured, oldActual, newAddr)
}

func isSameListenEndpoint(oldConfigured, oldActual, newAddr string) bool {
	newTrim := strings.TrimSpace(newAddr)
	if newTrim == "" {
		return false
	}
	newHost, newPort, err := net.SplitHostPort(newTrim)
	if err != nil || newPort == "0" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(oldConfigured), newTrim) {
		return true
	}
	oldHost, oldPort, err := net.SplitHostPort(strings.TrimSpace(oldActual))
	if err != nil || oldPort != newPort {
		return false
	}
	normHost := func(h string) string {
		h = strings.ToLower(strings.TrimSpace(h))
		switch h {
		case "", "0.0.0.0", "::", "[::]":
			return "*"
		default:
			return h
		}
	}
	nh, oh := normHost(newHost), normHost(oldHost)
	return nh == oh || nh == "*" || oh == "*"
}
