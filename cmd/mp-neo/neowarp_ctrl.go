package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaproxy"
)

// neoWarpInstance 运行中的单个 Neo-Warp 反代实例（对应一路监听端口与一台媒体服务器）。
type neoWarpInstance struct {
	id           string
	name         string
	serverName   string
	serverType   string
	upstreamURL  string // 已脱敏，仅用于日志/状态展示
	listenAddr   string
	configured   string // 原始 listen_addr，用于同端口判断
	proxy        *mediaproxy.Proxy
	server       *http.Server
	listener     net.Listener
	serveDone    chan struct{}
	unregCaches  func()
	running      bool
	instanceSpec mediaproxy.InstanceConfig
}

// neoWarpController 管理多个独立监听端口的 Neo-Warp Emby/Jellyfin 302 反代生命周期
// （硬红线：严禁 Plex 反代）。每个实例共用同一套签名、云盘解析与缓存策略，但独立监听、独立 302。
type neoWarpController struct {
	opMu           sync.Mutex // 串行化 Start / Stop / SetCacheRegistry 生命周期变更，不阻塞 Status / Metrics
	mu             sync.Mutex
	instances      map[string]*neoWarpInstance
	lastStartedCfg *mediaproxy.Config
	cacheReg       *cache.Registry
	signingSecret  string
	cloudResolver  domain.CloudLinkResolver
	strmStore      domain.StrmMetaStore
	mediaReader              domain.MediaServerReader
	playHealHook             func(ctx context.Context, rec *domain.StrmRecord) (*domain.StrmRecord, error)
	streamHTTPClientProvider func(ctx context.Context, storageSlug string) (*http.Client, error)
	streamAuthRetryHook      func(ctx context.Context, storageSlug string, statusCode int) bool
	streamAuthRetryHookEx    func(ctx context.Context, storageSlug string, statusCode int, failedAuth string) bool
	logs                     *logging.Manager
}

func newNeoWarpController(
	signingSecret string,
	cloudResolver domain.CloudLinkResolver,
	strmStore domain.StrmMetaStore,
	mediaReader domain.MediaServerReader,
	logs *logging.Manager,
) *neoWarpController {
	return &neoWarpController{
		instances:     make(map[string]*neoWarpInstance),
		signingSecret: signingSecret,
		cloudResolver: cloudResolver,
		strmStore:     strmStore,
		mediaReader:   mediaReader,
		logs:          logs,
	}
}

func (c *neoWarpController) SetCacheRegistry(reg *cache.Registry) {
	c.opMu.Lock()
	defer c.opMu.Unlock()

	c.mu.Lock()
	c.cacheReg = reg
	current := make([]*neoWarpInstance, 0, len(c.instances))
	for _, inst := range c.instances {
		current = append(current, inst)
	}
	c.mu.Unlock()

	for _, inst := range current {
		oldUnreg := inst.unregCaches
		var newUnreg func()
		if inst.proxy != nil && reg != nil {
			newUnreg = inst.proxy.RegisterCaches(reg)
		}
		if oldUnreg != nil {
			oldUnreg()
		}
		c.mu.Lock()
		inst.unregCaches = newUnreg
		c.mu.Unlock()
	}
}

// SetPlayHealHook 注入 STRM 播放自愈回调（供 Neo-Warp 携旧 neo_sig 解析失败时单飞自愈重试）。
func (c *neoWarpController) SetPlayHealHook(fn func(ctx context.Context, rec *domain.StrmRecord) (*domain.StrmRecord, error)) {
	c.mu.Lock()
	c.playHealHook = fn
	c.mu.Unlock()
}

// SetStreamProxyHooks 注入服务端流式代理网络客户端提供者与 401/403 透明重试钩子（供 Google Drive 等 ProxyStream 模式）。
func (c *neoWarpController) SetStreamProxyHooks(
	clientProvider func(ctx context.Context, storageSlug string) (*http.Client, error),
	retryHook func(ctx context.Context, storageSlug string, statusCode int) bool,
) {
	c.mu.Lock()
	c.streamHTTPClientProvider = clientProvider
	c.streamAuthRetryHook = retryHook
	c.mu.Unlock()
}

// SetStreamAuthRetryHookEx 注入带失败 Authorization 头的 401/403 精准重试钩子（防并发 403 误杀健康 SA，GD-17）。
func (c *neoWarpController) SetStreamAuthRetryHookEx(
	retryHookEx func(ctx context.Context, storageSlug string, statusCode int, failedAuth string) bool,
) {
	c.mu.Lock()
	c.streamAuthRetryHookEx = retryHookEx
	c.mu.Unlock()
}

// InvalidateStrmCache 主动清理所有运行中 Neo-Warp 实例的 MediaSource 映射与直链缓存。
func (c *neoWarpController) InvalidateStrmCache(strmPath, cloudPath, pickCode string) {
	c.mu.Lock()
	current := make([]*neoWarpInstance, 0, len(c.instances))
	for _, inst := range c.instances {
		current = append(current, inst)
	}
	c.mu.Unlock()
	for _, inst := range current {
		if inst.proxy != nil {
			inst.proxy.InvalidateStrmCache(strmPath, cloudPath, pickCode)
		}
	}
}

// InvalidateStorageLinkCache 主动清理所有运行中 Neo-Warp 实例中指定云存储的全部直链缓存（用于云盘切号、断开与交付模式切换，GD-15）。
func (c *neoWarpController) InvalidateStorageLinkCache(storageSlug string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	current := make([]*neoWarpInstance, 0, len(c.instances))
	for _, inst := range c.instances {
		current = append(current, inst)
	}
	c.mu.Unlock()
	for _, inst := range current {
		if inst.proxy != nil {
			inst.proxy.InvalidateStorageLinkCache(storageSlug)
		}
	}
}

func (c *neoWarpController) Status() map[string]any {
	c.mu.Lock()
	ids := make([]string, 0, len(c.instances))
	for id := range c.instances {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	list := make([]map[string]any, 0, len(ids))
	var first *neoWarpInstance
	for _, id := range ids {
		inst := c.instances[id]
		if inst == nil {
			continue
		}
		if first == nil && inst.running {
			first = inst
		}
		if first == nil {
			first = inst
		}
		list = append(list, map[string]any{
			"id":           inst.id,
			"name":         inst.name,
			"server_name":  inst.serverName,
			"server_type":  inst.serverType,
			"listen_addr":  inst.listenAddr,
			"upstream_url": inst.upstreamURL,
			"running":      inst.running,
			"enabled":      true,
		})
	}
	status := map[string]any{
		"running":   len(list) > 0 && first != nil && first.running,
		"instances": list,
	}
	if first != nil {
		status["listen_addr"] = first.listenAddr
		status["server_type"] = first.serverType
		status["upstream_url"] = first.upstreamURL
	}
	c.mu.Unlock()
	return status
}

func (c *neoWarpController) Metrics() mediaproxy.MetricsSnapshot {
	c.mu.Lock()
	current := make([]*neoWarpInstance, 0, len(c.instances))
	for _, inst := range c.instances {
		if inst != nil && inst.proxy != nil {
			current = append(current, inst)
		}
	}
	c.mu.Unlock()
	if len(current) == 0 {
		return mediaproxy.MetricsSnapshot{}
	}
	agg := mediaproxy.MetricsSnapshot{}
	var latencyWeight float64
	for _, inst := range current {
		snap := inst.proxy.Metrics()
		agg.Redirect302Total += snap.Redirect302Total
		agg.CacheHits += snap.CacheHits
		agg.CacheMisses += snap.CacheMisses
		agg.SingleflightCoalesce += snap.SingleflightCoalesce
		agg.HeadFastHandled += snap.HeadFastHandled
		agg.FFprobeBlocked += snap.FFprobeBlocked
		agg.MediaStreamsInjected += snap.MediaStreamsInjected
		agg.NeoSigFastPath += snap.NeoSigFastPath
		agg.PrewarmDetailCount += snap.PrewarmDetailCount
		agg.PrewarmProgressCount += snap.PrewarmProgressCount
		agg.ImageCacheHits += snap.ImageCacheHits
		agg.SubtitleCacheHits += snap.SubtitleCacheHits
		agg.SRTConvertedToASS += snap.SRTConvertedToASS
		agg.SRTGuardSkipped += snap.SRTGuardSkipped
		agg.ActiveWebSockets += snap.ActiveWebSockets
		latencyWeight += float64(snap.Redirect302Total)
		agg.AvgRedirectLatencyUs += snap.AvgRedirectLatencyUs * float64(snap.Redirect302Total)
	}
	if hits := agg.CacheHits + agg.CacheMisses; hits > 0 {
		agg.CacheHitRate = float64(agg.CacheHits) / float64(hits)
	}
	if latencyWeight > 0 {
		agg.AvgRedirectLatencyUs /= latencyWeight
	}
	return agg
}

type preparedWarpInstance struct {
	inst    mediaproxy.InstanceConfig
	cfg     mediaproxy.Config
	proxy   *mediaproxy.Proxy
	safeURL string
}

func (c *neoWarpController) withDeps(cfg mediaproxy.Config) mediaproxy.Config {
	if cfg.SigningSecret == "" {
		cfg.SigningSecret = c.signingSecret
	}
	cfg.CloudResolver = c.cloudResolver
	cfg.StrmStore = c.strmStore
	cfg.MediaReader = c.mediaReader
	c.mu.Lock()
	if cfg.PlayHealHook == nil {
		cfg.PlayHealHook = c.playHealHook
	}
	if cfg.StreamHTTPClientProvider == nil {
		cfg.StreamHTTPClientProvider = c.streamHTTPClientProvider
	}
	if cfg.StreamAuthRetryHook == nil {
		cfg.StreamAuthRetryHook = c.streamAuthRetryHook
	}
	if cfg.StreamAuthRetryHookEx == nil {
		cfg.StreamAuthRetryHookEx = c.streamAuthRetryHookEx
	}
	c.mu.Unlock()
	if c.logs != nil {
		cfg.Logger = c.logs.Logger(domain.ScopeMediaProxy)
	}
	cfg.Enabled = true
	return cfg
}

// prepareConfig 校验多实例配置并构建（但不监听）所有待启动 Proxy。
func (c *neoWarpController) prepareConfig(cfg mediaproxy.Config) (mediaproxy.Config, []preparedWarpInstance, error) {
	if err := mediaproxy.ValidateConfig(cfg, true, true); err != nil {
		return cfg, nil, err
	}
	instances := cfg.EffectiveInstances()
	if len(instances) == 0 {
		return cfg, nil, errors.New("Neo-Warp 没有可启动的反代实例")
	}
	normalized := cfg
	normalized.Instances = instances
	prepared := make([]preparedWarpInstance, 0, len(instances))
	cleanup := func() {
		for _, p := range prepared {
			if p.proxy != nil {
				p.proxy.Close()
			}
		}
	}
	for _, inst := range instances {
		if !inst.IsEnabled() {
			continue
		}
		instCfg := c.withDeps(normalized.ForInstance(inst))
		if strings.EqualFold(strings.TrimSpace(instCfg.ServerType), "plex") {
			cleanup()
			return cfg, nil, mediaproxy.ErrPlexProxyForbidden
		}
		p, err := mediaproxy.NewProxy(instCfg)
		if err != nil {
			cleanup()
			return cfg, nil, fmt.Errorf("反代实例 %s 初始化失败: %w", inst.ID, err)
		}
		prepared = append(prepared, preparedWarpInstance{
			inst:    inst,
			cfg:     instCfg,
			proxy:   p,
			safeURL: mediaproxy.SanitizeUpstreamURL(inst.UpstreamURL),
		})
	}
	if len(prepared) == 0 {
		return cfg, nil, errors.New("Neo-Warp 至少需要启用一个反代实例")
	}
	return normalized, prepared, nil
}

// Start 启动或热重载全部 Neo-Warp 反代实例（原子切换并支持失败回滚）。
func (c *neoWarpController) Start(ctx context.Context, cfg mediaproxy.Config) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()

	normalized, prepared, err := c.prepareConfig(cfg)
	if err != nil {
		return err
	}

	c.mu.Lock()
	var oldCfg *mediaproxy.Config
	if c.lastStartedCfg != nil {
		cp := *c.lastStartedCfg
		oldCfg = &cp
	}
	c.mu.Unlock()

	c.stopAllLocked(ctx)

	if err := c.startPreparedLocked(ctx, normalized, prepared); err != nil {
		if oldCfg != nil {
			if restoreErr := c.restoreConfigLocked(ctx, *oldCfg); restoreErr != nil && c.logs != nil {
				c.logs.Logger(domain.ScopeMediaProxy).Error("Neo-Warp 启动失败后回滚旧实例失败", "error", restoreErr.Error())
			}
		}
		return err
	}
	c.mu.Lock()
	cp := normalized
	c.lastStartedCfg = &cp
	c.mu.Unlock()
	return nil
}

func (c *neoWarpController) restoreConfigLocked(ctx context.Context, cfg mediaproxy.Config) error {
	normalized, prepared, err := c.prepareConfig(cfg)
	if err != nil {
		return err
	}
	return c.startPreparedLocked(ctx, normalized, prepared)
}

func (c *neoWarpController) startPreparedLocked(ctx context.Context, normalized mediaproxy.Config, prepared []preparedWarpInstance) error {
	// 先确保所有端口可监听，再统一启动；绑定失败时清理已绑定/创建的实例。
	listeners := make([]net.Listener, len(prepared))
	for i, p := range prepared {
		ln, err := net.Listen("tcp", p.inst.ListenAddr)
		if err != nil {
			for j := 0; j < i; j++ {
				if listeners[j] != nil {
					_ = listeners[j].Close()
				}
			}
			for _, q := range prepared {
				q.proxy.Close()
			}
			return fmt.Errorf("Neo-Warp 监听 %s 失败（实例 %s）: %w", p.inst.ListenAddr, p.inst.ID, err)
		}
		listeners[i] = ln
	}

	c.mu.Lock()
	reg := c.cacheReg
	c.instances = make(map[string]*neoWarpInstance, len(prepared))
	c.mu.Unlock()

	for i, p := range prepared {
		ln := listeners[i]
		srv := &http.Server{
			Handler:           p.proxy,
			ReadHeaderTimeout: 15 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		done := make(chan struct{})
		unreg := p.proxy.RegisterCaches(reg)
		inst := &neoWarpInstance{
			id:           p.inst.ID,
			name:         p.inst.Name,
			serverName:   p.cfg.ServerName,
			serverType:   p.cfg.ServerType,
			upstreamURL:  p.safeURL,
			listenAddr:   ln.Addr().String(),
			configured:   strings.TrimSpace(p.inst.ListenAddr),
			proxy:        p.proxy,
			server:       srv,
			listener:     ln,
			serveDone:    done,
			unregCaches:  unreg,
			running:      true,
			instanceSpec: p.inst,
		}
		c.mu.Lock()
		c.instances[p.inst.ID] = inst
		c.mu.Unlock()

		if c.logs != nil {
			c.logs.Logger(domain.ScopeMediaProxy).Info("Neo-Warp 302 反代已启动",
				"instance", p.inst.ID,
				"name", p.inst.Name,
				"server_name", p.cfg.ServerName,
				"listen_addr", ln.Addr().String(),
				"server_type", p.cfg.ServerType,
				"upstream_url", p.safeURL,
			)
		}

		go func(inst *neoWarpInstance) {
			defer close(inst.serveDone)
			err := srv.Serve(ln)
			if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) && c.logs != nil {
				c.logs.Logger(domain.ScopeMediaProxy).Error("Neo-Warp 反代服务异常退出",
					"instance", inst.id, "error", err.Error())
			}
			c.mu.Lock()
			if cur, ok := c.instances[inst.id]; ok && cur == inst {
				cur.running = false
			}
			c.mu.Unlock()
		}(inst)
	}
	return nil
}

// Stop 优雅停止全部正在运行的 Neo-Warp 反代实例。
func (c *neoWarpController) Stop(ctx context.Context) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.stopAllLocked(ctx)
	c.mu.Lock()
	c.lastStartedCfg = nil
	c.mu.Unlock()
	return nil
}

func (c *neoWarpController) stopAllLocked(ctx context.Context) {
	c.mu.Lock()
	current := make([]*neoWarpInstance, 0, len(c.instances))
	for _, inst := range c.instances {
		current = append(current, inst)
	}
	c.instances = make(map[string]*neoWarpInstance)
	c.mu.Unlock()

	var wg sync.WaitGroup
	for _, inst := range current {
		wg.Add(1)
		go func(inst *neoWarpInstance) {
			defer wg.Done()
			shutdownCtx := ctx
			if shutdownCtx == nil {
				shutdownCtx = context.Background()
			}
			if inst.unregCaches != nil {
				inst.unregCaches()
			}
			if inst.server != nil {
				if err := inst.server.Shutdown(shutdownCtx); err != nil {
					_ = inst.server.Close()
				}
			}
			if inst.listener != nil {
				_ = inst.listener.Close()
			}
			if inst.serveDone != nil {
				select {
				case <-inst.serveDone:
				case <-shutdownCtx.Done():
				}
			}
			if inst.proxy != nil {
				inst.proxy.Close()
			}
		}(inst)
	}
	wg.Wait()
}
