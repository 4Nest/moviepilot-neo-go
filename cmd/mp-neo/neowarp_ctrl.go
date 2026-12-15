package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaproxy"
)

// neoWarpController 管理独立监听端口的 Neo-Warp Emby/Jellyfin 302 反代生命周期（硬红线：严禁 Plex 反代）。
type neoWarpController struct {
	mu            sync.Mutex
	proxy         *mediaproxy.Proxy
	server        *http.Server
	listener      net.Listener
	serveDone     chan struct{}
	listenAddr    string
	running       bool
	serverType    string
	upstreamURL   string
	signingSecret string
	cloudResolver domain.CloudLinkResolver
	strmStore     domain.StrmMetaStore
	mediaReader   domain.MediaServerReader
	logs          *logging.Manager
}

func newNeoWarpController(
	signingSecret string,
	cloudResolver domain.CloudLinkResolver,
	strmStore domain.StrmMetaStore,
	mediaReader domain.MediaServerReader,
	logs *logging.Manager,
) *neoWarpController {
	return &neoWarpController{
		signingSecret: signingSecret,
		cloudResolver: cloudResolver,
		strmStore:     strmStore,
		mediaReader:   mediaReader,
		logs:          logs,
	}
}

func (c *neoWarpController) Status() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]any{
		"running":      c.running,
		"listen_addr":  c.listenAddr,
		"server_type":  c.serverType,
		"upstream_url": c.upstreamURL,
	}
}

func (c *neoWarpController) Metrics() mediaproxy.MetricsSnapshot {
	c.mu.Lock()
	p := c.proxy
	c.mu.Unlock()
	if p == nil {
		return mediaproxy.MetricsSnapshot{}
	}
	return p.Metrics()
}

func (c *neoWarpController) Start(ctx context.Context, cfg mediaproxy.Config) error {
	if strings.EqualFold(strings.TrimSpace(cfg.ServerType), "plex") {
		return mediaproxy.ErrPlexProxyForbidden
	}
	if strings.TrimSpace(cfg.ServerType) == "" {
		cfg.ServerType = "emby"
	}
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		return errors.New("Neo-Warp 缺少 listen_addr 配置")
	}
	if strings.TrimSpace(cfg.UpstreamURL) == "" {
		return errors.New("Neo-Warp 缺少 upstream_url 配置")
	}
	if cfg.SigningSecret == "" {
		cfg.SigningSecret = c.signingSecret
	}
	cfg.CloudResolver = c.cloudResolver
	cfg.StrmStore = c.strmStore
	cfg.MediaReader = c.mediaReader
	if c.logs != nil {
		cfg.Logger = c.logs.Logger(domain.ScopeMediaProxy)
	}
	cfg.Enabled = true

	p, err := mediaproxy.NewProxy(cfg)
	if err != nil {
		return err
	}

	// 先优雅释放旧监听端口再重新 bind，避免同端口（如 :8091）配置热重启报 address already in use
	_ = c.Stop(ctx)

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		p.Close()
		return fmt.Errorf("Neo-Warp 监听 %s 失败: %w", cfg.ListenAddr, err)
	}

	srv := &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	done := make(chan struct{})
	c.mu.Lock()
	c.proxy = p
	c.server = srv
	c.listener = ln
	c.serveDone = done
	c.listenAddr = ln.Addr().String()
	c.serverType = cfg.ServerType
	c.upstreamURL = cfg.UpstreamURL
	c.running = true
	c.mu.Unlock()

	if c.logs != nil {
		c.logs.Logger(domain.ScopeMediaProxy).Info("Neo-Warp 302 反代已启动",
			"listen_addr", ln.Addr().String(),
			"server_type", cfg.ServerType,
			"upstream_url", cfg.UpstreamURL,
		)
	}

	go func() {
		defer close(done)
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) && c.logs != nil {
			c.logs.Logger(domain.ScopeMediaProxy).Error("Neo-Warp 反代服务异常退出", "error", err.Error())
		}
		c.mu.Lock()
		if c.server == srv {
			c.running = false
		}
		c.mu.Unlock()
	}()
	return nil
}

func (c *neoWarpController) Stop(ctx context.Context) error {
	c.mu.Lock()
	srv := c.server
	p := c.proxy
	ln := c.listener
	done := c.serveDone
	c.server = nil
	c.proxy = nil
	c.listener = nil
	c.serveDone = nil
	c.running = false
	c.mu.Unlock()

	var errs []error
	if srv != nil {
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
			errs = append(errs, err)
		}
	}
	if ln != nil {
		// 显式关闭 listener，防止 srv.Serve 协程尚未注册到 trackListener 时 Shutdown 未释放端口导致热重启 bind 失败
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
