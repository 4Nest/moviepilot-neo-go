package mediaproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
)

const defaultASSHeader = `[Script Info]
ScriptType: v4.00+
PlayResX: 1920
PlayResY: 1080
ScaledBorderAndShadow: yes

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,PingFang SC,62,&H00FFFFFF,&H000000FF,&H00181818,&H64000000,-1,0,0,0,100,100,0,0,1,2.2,1.0,2,40,40,42,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
`

var (
	rePlaybackInfoPath     = regexp.MustCompile(`(?i)^/(?:emby/)?items/([^/]+)/playbackinfo$`)
	reVideoStreamPath      = regexp.MustCompile(`(?i)^/(?:emby/)?(?:videos/([^/]+)/(?:stream|original)(?:\.[^/]+)?|items/([^/]+)/download)$`)
	reUserItemDetail       = regexp.MustCompile(`(?i)^/(?:emby/)?users/[^/]+/items/([^/]+)$`)
	rePlayingProgress      = regexp.MustCompile(`(?i)^/(?:emby/)?sessions/playing/progress$`)
	reImagePath            = regexp.MustCompile(`(?i)^/(?:emby/)?items/[^/]+/images/[^/]+(?:/[^/]+)?$`)
	reSubtitlePath         = regexp.MustCompile(`(?i)^/(?:emby/)?videos/[^/]+/[^/]+/subtitles/\d+(?:/\d+)?/stream\.([^/?]+)$`)
	reSRTTimeLine          = regexp.MustCompile(`^(\d{2}):(\d{2}):(\d{2})[,.](\d{3})\s*-->\s*(\d{2}):(\d{2}):(\d{2})[,.](\d{3})`)
	reBlankLineSplit       = regexp.MustCompile(`\n[ \t]*\n+`)
	reSRTItalicOpen        = regexp.MustCompile(`(?i)<i(?:\s[^>]*)?>`)
	reSRTItalicClose       = regexp.MustCompile(`(?i)</i>`)
	reSRTBoldOpen          = regexp.MustCompile(`(?i)<b(?:\s[^>]*)?>`)
	reSRTBoldClose         = regexp.MustCompile(`(?i)</b>`)
	reSRTUnderOpen         = regexp.MustCompile(`(?i)<u(?:\s[^>]*)?>`)
	reSRTUnderClose        = regexp.MustCompile(`(?i)</u>`)
	reSRTHtmlTag           = regexp.MustCompile(`</?[A-Za-z][^>]*>`)
	reBaseHTMLCrossOrg     = regexp.MustCompile(`(?i)(\.crossOrigin\s*=\s*["']anonymous["']|crossorigin\s*=\s*["']anonymous["'])`)
	reGetCrossOriginHeader = regexp.MustCompile(`(?i)(getCrossOriginValue\s*(?:[:=]\s*function\s*)?\([^)]*\)\s*)\{`)
	reSetAttrCrossOrigin   = regexp.MustCompile(`(?i)setAttribute\(\s*(?:"crossorigin"|'crossorigin')\s*,\s*(?:"anonymous"|'anonymous')\s*\)`)
	reDataAppVersion       = regexp.MustCompile(`(?i)(data-appversion\s*=\s*["'])([^"']+)(["'])`)
)

const (
	maxSourceMappings             = 8192
	sourceMappingTTL              = 24 * time.Hour
	maxPrewarmSeen                = 4096
	maxCachedImageBytes           = 16 << 20
	maxVerifiedAuthTokens         = 4096
	maxVerifiedItemsPerToken      = 2048
	verifiedAuthTokenTTL          = 30 * time.Minute
	defaultPlaybackBlockedTimeout = 30 * time.Second
	defaultPlaybackProbeTimeout   = 90 * time.Second
)

// Proxy 是 Neo-Warp Emby/Jellyfin 极速起播 302 反代中间件（可直接挂入独立 http.Server 或子路由）。
type Proxy struct {
	cfg                    Config
	upstreamURL            *url.URL
	transport              *http.Transport
	httpClient             *http.Client
	playbackHTTPClient     *http.Client // 复用 transport 且无 30s 硬超时，由 PlaybackInfo 按场景 context.WithTimeout 精确管控
	playbackBlockedTimeout time.Duration
	playbackProbeTimeout   time.Duration
	reverseProxy           *httputil.ReverseProxy
	linkCache              *LinkCache
	imageCache             *EdgeCache
	subtitleCache          *EdgeCache
	metrics                *metricsCollector

	sourceMu    sync.RWMutex
	byItemMS    map[string]itemSourceMapping // key: itemID|msID
	byItemFirst map[string]itemSourceMapping // key: itemID

	prewarmMu    sync.Mutex
	prewarmSeen  map[string]time.Time
	prewarmTimes []time.Time

	authTokenMu        sync.RWMutex
	verifiedTokens     map[[32]byte]time.Time
	verifiedItemAccess map[[32]byte]map[string]time.Time

	itemAccessSF singleflight.Group // 按 (tokenHash, itemID) 折叠无 neo_sig 通道 2/3 上游 ACL 核验
	playHealSF   singleflight.Group // 按 strmPath 折叠播放期 STRM 死链自愈调用
}

// NewProxy 构建 Neo-Warp Emby/Jellyfin 302 反代引擎；若 ServerType=="plex" 立即拒绝。
func NewProxy(cfg Config) (*Proxy, error) {
	upURL, trustedNets, err := cfg.validateAndApplyDefaults()
	if err != nil {
		return nil, err
	}

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 45 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			ClientSessionCache: tls.NewLRUClientSessionCache(128),
			InsecureSkipVerify: cfg.UpstreamInsecureSkipVerify, //nolint:gosec // 仅在用户显式允许局域网自签 HTTPS 上游（如绿联 9443）时启用
		},
	}

	metrics := &metricsCollector{}
	rp := httputil.NewSingleHostReverseProxy(upURL)
	rp.Transport = transport
	origDirector := rp.Director
	rp.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = upURL.Host
	}

	return &Proxy{
		cfg:                    cfg,
		upstreamURL:            upURL,
		transport:              transport,
		httpClient:             &http.Client{Transport: transport, Timeout: 30 * time.Second},
		playbackHTTPClient:     &http.Client{Transport: transport},
		playbackBlockedTimeout: defaultPlaybackBlockedTimeout,
		playbackProbeTimeout:   defaultPlaybackProbeTimeout,
		reverseProxy:           rp,
		linkCache:              NewLinkCache(cfg.CloudResolver, cfg.IPBucketMode, trustedNets, cfg.LinkRefreshAhead, cfg.LinkFallbackTTL, metrics),
		imageCache:             NewEdgeCache(cfg.ImageCacheMaxBytes, cfg.ImageCacheTTL),
		subtitleCache:          NewEdgeCache(cfg.SubtitleCacheMaxBytes, cfg.SubtitleCacheTTL),
		metrics:                metrics,
		byItemMS:               make(map[string]itemSourceMapping),
		byItemFirst:            make(map[string]itemSourceMapping),
		prewarmSeen:            make(map[string]time.Time),
		verifiedTokens:         make(map[[32]byte]time.Time),
		verifiedItemAccess:     make(map[[32]byte]map[string]time.Time),
	}, nil
}

// Metrics 返回实时指标快照。
func (p *Proxy) Metrics() MetricsSnapshot {
	return p.metrics.snapshot()
}

// RegisterCaches 将当前反代实例的直链、图片与字幕缓存注册到全局缓存观测注册表，返回统一注销函数。
func (p *Proxy) RegisterCaches(reg *cache.Registry) func() {
	if p == nil || reg == nil {
		return func() {}
	}
	// 多实例共享同一个 cache.Registry 时必须按实例隔离桶名，否则后注册实例会覆盖前者。
	scope := strings.TrimSpace(p.cfg.ServerName)
	if scope == "" {
		scope = strings.TrimSpace(p.cfg.ListenAddr)
	}
	if scope == "" {
		scope = "default"
	}
	suffix := ":" + scope
	labelSuffix := " · " + scope
	var unregs []func()
	add := func(b cache.Bucket) {
		if b != nil {
			unregs = append(unregs, reg.Register(b))
		}
	}
	if p.linkCache != nil {
		add(p.linkCache.AsBucket("mediaproxy:links"+suffix, "Neo-Warp 302 直链缓存"+labelSuffix))
	}
	if p.imageCache != nil {
		add(p.imageCache.AsBucket("mediaproxy:images"+suffix, "Neo-Warp 图片边缘缓存"+labelSuffix))
	}
	if p.subtitleCache != nil {
		add(p.subtitleCache.AsBucket("mediaproxy:subtitles"+suffix, "Neo-Warp 字幕边缘缓存"+labelSuffix))
	}
	return func() {
		for _, fn := range unregs {
			fn()
		}
	}
}

// Close 释放上游 HTTP/2 常驻连接池与边缘缓存后台清理协程。
func (p *Proxy) Close() {
	if p == nil {
		return
	}
	if p.transport != nil {
		p.transport.CloseIdleConnections()
	}
	if p.imageCache != nil {
		p.imageCache.Close()
	}
	if p.subtitleCache != nil {
		p.subtitleCache.Close()
	}
}

// InvalidateStrmCache 按 strmPath / cloudPath / pickCode 精准清理内存 MediaSource 映射与直链缓存，
// 供 L4 监听 EventStrmUpdated / EventStrmDeleted 事件或播放自愈后驱逐旧直链调用。
func (p *Proxy) InvalidateStrmCache(strmPath, cloudPath, pickCode string) {
	p.invalidateStrmCacheWithRemoteFileID(strmPath, cloudPath, pickCode, "")
}

// InvalidateStorageLinkCache 按存储标识（如 "gdrive"）原子驱逐该存储全部直链缓存与在途刷新（GD-15）。
func (p *Proxy) InvalidateStorageLinkCache(storageSlug string) {
	if p == nil || p.linkCache == nil {
		return
	}
	p.linkCache.InvalidateByStorage(storageSlug)
}

func (p *Proxy) invalidateStrmCacheWithRemoteFileID(strmPath, cloudPath, pickCode, remoteFileID string) {
	if p == nil {
		return
	}
	normStrm := normalizeSlashPath(strmPath)
	normCloud := normalizeSlashPath(cloudPath)
	pc := strings.TrimSpace(pickCode)
	rf := strings.TrimSpace(remoteFileID)
	if normStrm == "" && normCloud == "" && pc == "" && rf == "" {
		return
	}

	matchMapping := func(m itemSourceMapping) bool {
		if normStrm != "" && normalizeSlashPath(m.StrmPath) == normStrm {
			return true
		}
		if normCloud != "" && normalizeSlashPath(m.CloudPath) == normCloud {
			return true
		}
		if pc != "" && strings.TrimSpace(m.PickCode) == pc {
			return true
		}
		if rf != "" && strings.TrimSpace(m.RemoteFileID) == rf {
			return true
		}
		return false
	}

	extraPickCodes := make(map[string]struct{})
	extraCloudPaths := make(map[string]struct{})
	extraRemoteFileIDs := make(map[string]struct{})
	p.sourceMu.Lock()
	for k, m := range p.byItemMS {
		if matchMapping(m) {
			if mpc := strings.TrimSpace(m.PickCode); mpc != "" && mpc != pc {
				extraPickCodes[mpc] = struct{}{}
			}
			if mcp := normalizeSlashPath(m.CloudPath); mcp != "" && mcp != normCloud {
				extraCloudPaths[mcp] = struct{}{}
			}
			if mrf := strings.TrimSpace(m.RemoteFileID); mrf != "" && mrf != rf {
				extraRemoteFileIDs[mrf] = struct{}{}
			}
			delete(p.byItemMS, k)
		}
	}
	for k, m := range p.byItemFirst {
		if matchMapping(m) {
			if mpc := strings.TrimSpace(m.PickCode); mpc != "" && mpc != pc {
				extraPickCodes[mpc] = struct{}{}
			}
			if mcp := normalizeSlashPath(m.CloudPath); mcp != "" && mcp != normCloud {
				extraCloudPaths[mcp] = struct{}{}
			}
			if mrf := strings.TrimSpace(m.RemoteFileID); mrf != "" && mrf != rf {
				extraRemoteFileIDs[mrf] = struct{}{}
			}
			delete(p.byItemFirst, k)
		}
	}
	p.sourceMu.Unlock()

	if p.linkCache != nil {
		p.linkCache.InvalidateWithRemoteFileID(pc, normCloud, rf)
		for epc := range extraPickCodes {
			p.linkCache.InvalidateWithRemoteFileID(epc, "", "")
		}
		for ecp := range extraCloudPaths {
			p.linkCache.InvalidateWithRemoteFileID("", ecp, "")
		}
		for erf := range extraRemoteFileIDs {
			p.linkCache.InvalidateWithRemoteFileID("", "", erf)
		}
	}
}

func (p *Proxy) saveSourceMapping(m itemSourceMapping) {
	now := time.Now()
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = now
	}
	p.sourceMu.Lock()
	defer p.sourceMu.Unlock()

	// 容量或 TTL 守卫：防止大媒体库长跑内存无限增长
	if len(p.byItemMS) >= maxSourceMappings || len(p.byItemFirst) >= maxSourceMappings {
		p.evictSourceMappingsLocked(now)
	}
	if m.MediaSourceID != "" {
		p.byItemMS[m.ItemID+"|"+m.MediaSourceID] = m
	}
	// byItemFirst 仅保留首个主版本（IsPrimary 或首次写入/已过期），不被多版本末尾项覆盖
	prev, exists := p.byItemFirst[m.ItemID]
	if !exists || m.IsPrimary || now.Sub(prev.UpdatedAt) > sourceMappingTTL {
		p.byItemFirst[m.ItemID] = m
	}
}

func (p *Proxy) evictSourceMappingsLocked(now time.Time) {
	cutoff := now.Add(-sourceMappingTTL)
	for k, v := range p.byItemMS {
		if v.UpdatedAt.Before(cutoff) {
			delete(p.byItemMS, k)
		}
	}
	for k, v := range p.byItemFirst {
		if v.UpdatedAt.Before(cutoff) {
			delete(p.byItemFirst, k)
		}
	}
	// 若仍超限，一次性按 UpdatedAt 排序淘汰最旧的 25%（O(N log N) <1ms，避免持锁抖动）
	evictOldest := func(m map[string]itemSourceMapping, target int) {
		if len(m) <= target {
			return
		}
		type kv struct {
			k  string
			ts time.Time
		}
		list := make([]kv, 0, len(m))
		for k, v := range m {
			list = append(list, kv{k: k, ts: v.UpdatedAt})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ts.Before(list[j].ts) })
		drop := len(m) - target
		for i := 0; i < drop; i++ {
			delete(m, list[i].k)
		}
	}
	target := maxSourceMappings * 3 / 4
	evictOldest(p.byItemMS, target)
	evictOldest(p.byItemFirst, target)
}

func (p *Proxy) lookupSourceMapping(itemID, mediaSourceID string) (itemSourceMapping, bool) {
	now := time.Now()
	p.sourceMu.RLock()
	defer p.sourceMu.RUnlock()
	if mediaSourceID != "" {
		if m, ok := p.byItemMS[itemID+"|"+mediaSourceID]; ok && now.Sub(m.UpdatedAt) <= sourceMappingTTL {
			return m, true
		}
		// 显式携带非空 MediaSourceId 但精确映射未命中时，严禁回退 byItemFirst 串播其他版本
		return itemSourceMapping{}, false
	}
	m, ok := p.byItemFirst[itemID]
	if ok && now.Sub(m.UpdatedAt) <= sourceMappingTTL {
		return m, true
	}
	return itemSourceMapping{}, false
}

// recordVerifiedEmbyToken 记录已通过上游 Emby 鉴权接口（200 OK）的 Token 单向哈希（绝不明文驻留内存）。
// 仅作为会话级观测记录；通道 2/3 条目访问权限必须通过 recordVerifiedItemAccess / hasVerifiedItemAccess 按 (token, itemID) 维度核验。
func (p *Proxy) recordVerifiedEmbyToken(tok string) {
	tok = strings.TrimSpace(tok)
	if p == nil || tok == "" {
		return
	}
	sum := sha256.Sum256([]byte(tok))
	now := time.Now()
	p.authTokenMu.Lock()
	defer p.authTokenMu.Unlock()
	if p.verifiedTokens == nil {
		p.verifiedTokens = make(map[[32]byte]time.Time)
	}
	if len(p.verifiedTokens) >= maxVerifiedAuthTokens {
		cutoff := now.Add(-verifiedAuthTokenTTL)
		for k, ts := range p.verifiedTokens {
			if ts.Before(cutoff) {
				delete(p.verifiedTokens, k)
				delete(p.verifiedItemAccess, k)
			}
		}
		if len(p.verifiedTokens) >= maxVerifiedAuthTokens {
			type tk struct {
				k  [32]byte
				ts time.Time
			}
			list := make([]tk, 0, len(p.verifiedTokens))
			for k, ts := range p.verifiedTokens {
				list = append(list, tk{k: k, ts: ts})
			}
			sort.Slice(list, func(i, j int) bool { return list[i].ts.Before(list[j].ts) })
			drop := len(p.verifiedTokens) - maxVerifiedAuthTokens*3/4
			for i := 0; i < drop; i++ {
				delete(p.verifiedTokens, list[i].k)
				delete(p.verifiedItemAccess, list[i].k)
			}
		}
	}
	p.verifiedTokens[sum] = now
}

// recordVerifiedItemAccess 记录该 Emby Token 已经上游 Emby 鉴权允许访问指定 itemID（按 (tokenHash, itemID) 严格隔离）。
func (p *Proxy) recordVerifiedItemAccess(tok, itemID string) {
	tok = strings.TrimSpace(tok)
	itemID = strings.TrimSpace(itemID)
	if p == nil || tok == "" || itemID == "" {
		return
	}
	sum := sha256.Sum256([]byte(tok))
	now := time.Now()
	p.authTokenMu.Lock()
	defer p.authTokenMu.Unlock()
	if p.verifiedTokens == nil {
		p.verifiedTokens = make(map[[32]byte]time.Time)
	}
	if p.verifiedItemAccess == nil {
		p.verifiedItemAccess = make(map[[32]byte]map[string]time.Time)
	}
	if len(p.verifiedItemAccess) >= maxVerifiedAuthTokens {
		cutoff := now.Add(-verifiedAuthTokenTTL)
		for k, ts := range p.verifiedTokens {
			if ts.Before(cutoff) {
				delete(p.verifiedTokens, k)
				delete(p.verifiedItemAccess, k)
			}
		}
		if len(p.verifiedItemAccess) >= maxVerifiedAuthTokens {
			type tk struct {
				k  [32]byte
				ts time.Time
			}
			list := make([]tk, 0, len(p.verifiedItemAccess))
			for k := range p.verifiedItemAccess {
				list = append(list, tk{k: k, ts: p.verifiedTokens[k]})
			}
			sort.Slice(list, func(i, j int) bool { return list[i].ts.Before(list[j].ts) })
			drop := len(p.verifiedItemAccess) - maxVerifiedAuthTokens*3/4
			for i := 0; i < drop; i++ {
				delete(p.verifiedTokens, list[i].k)
				delete(p.verifiedItemAccess, list[i].k)
			}
		}
	}
	p.verifiedTokens[sum] = now
	items := p.verifiedItemAccess[sum]
	if items == nil {
		items = make(map[string]time.Time)
		p.verifiedItemAccess[sum] = items
	}
	if len(items) >= maxVerifiedItemsPerToken {
		cutoff := now.Add(-verifiedAuthTokenTTL)
		for id, ts := range items {
			if ts.Before(cutoff) {
				delete(items, id)
			}
		}
		if len(items) >= maxVerifiedItemsPerToken {
			type it struct {
				id string
				ts time.Time
			}
			list := make([]it, 0, len(items))
			for id, ts := range items {
				list = append(list, it{id: id, ts: ts})
			}
			sort.Slice(list, func(i, j int) bool { return list[i].ts.Before(list[j].ts) })
			drop := len(items) - maxVerifiedItemsPerToken*3/4
			for i := 0; i < drop; i++ {
				delete(items, list[i].id)
			}
		}
	}
	items[itemID] = now
}

// hasVerifiedItemAccess 检查该 Emby Token 在有效期内是否已经上游 Emby 鉴权确认有权访问指定 itemID。
func (p *Proxy) hasVerifiedItemAccess(tok, itemID string) bool {
	tok = strings.TrimSpace(tok)
	itemID = strings.TrimSpace(itemID)
	if p == nil || tok == "" || itemID == "" {
		return false
	}
	sum := sha256.Sum256([]byte(tok))
	p.authTokenMu.RLock()
	items := p.verifiedItemAccess[sum]
	ts, ok := items[itemID]
	p.authTokenMu.RUnlock()
	return ok && time.Since(ts) <= verifiedAuthTokenTTL
}

// revokeEmbyToken 在上游返回 401 时吊销该 Token 关联的全部会话与条目 ACL 缓存。
func (p *Proxy) revokeEmbyToken(tok string) {
	tok = strings.TrimSpace(tok)
	if p == nil || tok == "" {
		return
	}
	sum := sha256.Sum256([]byte(tok))
	p.authTokenMu.Lock()
	delete(p.verifiedTokens, sum)
	delete(p.verifiedItemAccess, sum)
	p.authTokenMu.Unlock()
}

// isVerifiedEmbyToken 检查请求携带的 Emby Token 是否在有效期内已通过上游鉴权。
func (p *Proxy) isVerifiedEmbyToken(tok string) bool {
	tok = strings.TrimSpace(tok)
	if p == nil || tok == "" {
		return false
	}
	sum := sha256.Sum256([]byte(tok))
	p.authTokenMu.RLock()
	ts, ok := p.verifiedTokens[sum]
	p.authTokenMu.RUnlock()
	return ok && time.Since(ts) <= verifiedAuthTokenTTL
}

func (p *Proxy) buildUpstreamURL(reqPath, rawQuery string) string {
	u := *p.upstreamURL
	u.Path = singleJoiningSlash(p.upstreamURL.Path, reqPath)
	u.RawQuery = rawQuery
	return u.String()
}

func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	}
	return a + b
}

// ServeHTTP 是 Neo-Warp 统一入口，路由所有 Emby/Jellyfin 流量并执行按需加速、缓存与透传。
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 1. ClientFilter UA / X-Emby-Client 黑白名单校验
	if !p.allowClient(r) {
		if p.cfg.Logger != nil {
			p.cfg.Logger.WarnContext(r.Context(), "Neo-Warp 客户端过滤规则拦截请求",
				"client", r.Header.Get("X-Emby-Client"), "path", r.URL.Path, "reason", "client_filtered")
		}
		http.Error(w, "client blocked by Neo-Warp filter", http.StatusForbidden)
		return
	}

	// 2. WebSocket (/embywebsocket / /socket) 原生全双工透明升级透传
	if isWebSocketUpgrade(r) {
		p.proxyWebSocket(w, r)
		return
	}

	reqPath := r.URL.Path

	// 3. GET/HEAD /Videos/{id}/stream -> 毫秒级 302 直连（<0.2ms 缓存直出 + singleflight Range 折叠）
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if m := reVideoStreamPath.FindStringSubmatch(reqPath); len(m) > 0 {
			itemID := m[1]
			if itemID == "" {
				itemID = m[2]
			}
			p.handleVideoStream(w, r, itemID)
			return
		}
	}

	// 4. POST/GET /Items/{id}/PlaybackInfo -> 请求侧阻断 ffprobe + 响应侧回填 + 多版本独立 neo_sig
	if r.Method == http.MethodPost || r.Method == http.MethodGet {
		if m := rePlaybackInfoPath.FindStringSubmatch(reqPath); len(m) > 1 {
			p.handlePlaybackInfo(w, r, m[1])
			return
		}
	}

	// 5. POST /Sessions/Playing/Progress -> 阶段 2 片尾 T-180s 按同设备 UA 预解析后 1~2 集
	if r.Method == http.MethodPost && rePlayingProgress.MatchString(reqPath) {
		p.handlePlayingProgress(w, r)
		return
	}

	// 6. GET /Users/{uid}/Items/{id} -> 补全 MediaStreams + 阶段 1 详情页 T-3s 抢跑预热
	if r.Method == http.MethodGet {
		if m := reUserItemDetail.FindStringSubmatch(reqPath); len(m) > 1 {
			p.handleItemDetail(w, r, m[1])
			return
		}
	}

	// 7. Web 端 basehtmlplayer.js 跨域 302 补丁 & 可选 ExternalPlayerUrl 注入
	if r.Method == http.MethodGet {
		lowerPath := strings.ToLower(reqPath)
		if p.cfg.ModifyBaseHtmlPlayer && strings.Contains(lowerPath, "basehtmlplayer.js") {
			p.handleBaseHTMLPlayerPatch(w, r)
			return
		}
		if (p.cfg.ModifyBaseHtmlPlayer || p.cfg.ExternalPlayerURL != "") && (lowerPath == "/web/index.html" || lowerPath == "/index.html") {
			p.handleWebIndexInject(w, r)
			return
		}
	}

	// 8. 归一化缓存键的图片缓存（ImageCache）
	if r.Method == http.MethodGet && reImagePath.MatchString(reqPath) {
		p.handleCachedImage(w, r)
		return
	}

	// 9. 归一化缓存键的字幕缓存 + 带安全护栏的 Emby SRT -> ASS 转换
	if r.Method == http.MethodGet {
		if m := reSubtitlePath.FindStringSubmatch(reqPath); len(m) > 1 {
			p.handleCachedSubtitle(w, r, m[1])
			return
		}
	}

	// 10. 其余全部接口透明反向代理至上游 Emby / Jellyfin
	p.reverseProxy.ServeHTTP(w, r)
}

const maxPlayingProgressBodyBytes = 2 << 20

// handlePlayingProgress 透明转发进度上报并在片尾前 lead_seconds (默认 T-180s) 异步按同设备 UA 预热后 1~2 集。
func (p *Proxy) handlePlayingProgress(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil {
		p.reverseProxy.ServeHTTP(w, r)
		return
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxPlayingProgressBodyBytes+1))
	_ = r.Body.Close()
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	if len(bodyBytes) > maxPlayingProgressBodyBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	if p.cfg.PrewarmOnProgress && len(bodyBytes) > 0 {
		var prog struct {
			ItemID        string `json:"ItemId"`
			PositionTicks int64  `json:"PositionTicks"`
			RunTimeTicks  int64  `json:"RunTimeTicks"`
		}
		if json.Unmarshal(bodyBytes, &prog) == nil && prog.ItemID != "" {
			rt := prog.RunTimeTicks
			isKnownNonEpisode := false
			if m, ok := p.lookupSourceMapping(prog.ItemID, ""); ok {
				if rt <= 0 && m.RuntimeTicks > 0 {
					rt = m.RuntimeTicks
				}
				if m.ItemType != "" && !strings.EqualFold(m.ItemType, "Episode") && m.SeriesID == "" {
					isKnownNonEpisode = true
				}
			}
			if !isKnownNonEpisode && rt > 0 && prog.PositionTicks > 0 {
				remainSec := (rt - prog.PositionTicks) / 10_000_000
				if remainSec >= 0 && remainSec <= int64(p.cfg.PrewarmLeadSeconds) {
					p.triggerPrewarmNextEpisodes(
						prog.ItemID,
						r.Header.Get("User-Agent"),
						p.linkCache.ResolveIPBucket(r),
						p.linkCache.ResolvePlaybackClientIP(r),
						ExtractEmbyDeviceID(r),
						"progress",
						false,
					)
				}
			}
		}
	}

	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	r.ContentLength = int64(len(bodyBytes))
	p.reverseProxy.ServeHTTP(w, r)
}

// handleBaseHTMLPlayerPatch 替换 Emby Web basehtmlplayer.js 中的 crossOrigin="anonymous" 约束以支持浏览器直连 302。
func (p *Proxy) handleBaseHTMLPlayerPatch(w http.ResponseWriter, r *http.Request) {
	upURL := p.buildUpstreamURL(r.URL.Path, r.URL.RawQuery)
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upURL, nil)
	if err != nil {
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	copyRequestHeaders(upReq.Header, r.Header)
	upReq.Header.Del("Accept-Encoding")
	// 防止浏览器条件缓存返回 304 空体从而绕过 JS 跨域补丁
	upReq.Header.Del("If-None-Match")
	upReq.Header.Del("If-Modified-Since")

	resp, err := p.httpClient.Do(upReq)
	if err != nil {
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	body, err := readMaybeGzipped(resp)
	if err != nil {
		http.Error(w, "read error", http.StatusBadGateway)
		return
	}

	patched := PatchBaseHTMLPlayerJS(body)
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Del("Content-Encoding")
	if etag := strings.TrimSpace(w.Header().Get("ETag")); etag != "" {
		if strings.HasSuffix(etag, `"`) {
			w.Header().Set("ETag", strings.TrimSuffix(etag, `"`)+`-neowarp2"`)
		} else {
			w.Header().Set("ETag", etag+`-neowarp2`)
		}
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(patched)))
	w.Header().Set("X-Neo-Warp-Patched", "basehtmlplayer")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(patched)
}

// PatchBaseHTMLPlayerJS 移除或中和 Emby/Jellyfin Web 播放器脚本的 anonymous CORS 约束，允许跨域 302 播 115。
// WARP-05：使用大括号深度配对扫描器完整替换含嵌套 `{}` 的 getCrossOriginValue 函数体，避免正则提前截断产生 JS 语法错误。
func PatchBaseHTMLPlayerJS(src []byte) []byte {
	out := replaceGetCrossOriginValueBodies(string(src))
	out = reBaseHTMLCrossOrg.ReplaceAllStringFunc(out, func(m string) string {
		if strings.HasPrefix(m, ".") {
			return ".crossOrigin=null"
		}
		return ""
	})
	out = reSetAttrCrossOrigin.ReplaceAllStringFunc(out, func(m string) string {
		if strings.Contains(m, "'") && !strings.Contains(m, `"`) {
			return `removeAttribute('crossorigin')`
		}
		return `removeAttribute("crossorigin")`
	})
	return []byte(out)
}

// replaceGetCrossOriginValueBodies 使用括号深度配对扫描器替换 getCrossOriginValue 函数赋值与 ES6 方法简写体为 `{return null}`。
func replaceGetCrossOriginValueBodies(src string) string {
	var sb strings.Builder
	pos := 0
	for pos < len(src) {
		loc := reGetCrossOriginHeader.FindStringIndex(src[pos:])
		if loc == nil {
			sb.WriteString(src[pos:])
			break
		}
		matchEnd := pos + loc[1]
		openBrace := matchEnd - 1 // 正则末尾即为函数体开大括号 '{'

		closeBrace, ok := findMatchingBrace(src, openBrace)
		if !ok {
			// 未找到合法闭合大括号时保守原样保留
			sb.WriteString(src[pos:matchEnd])
			pos = matchEnd
			continue
		}
		sb.WriteString(src[pos:openBrace])
		sb.WriteString("{return null}")
		pos = closeBrace + 1
	}
	if sb.Len() == 0 {
		return src
	}
	return sb.String()
}

// findMatchingBrace 从 openIdx 处的 '{' 出发，按大括号深度配对查找匹配的 '}'，
// 自动跳过单/双引号字符串、模板字符串（含嵌套 `${...}`）以及单行/多行注释中的花括号。
func findMatchingBrace(s string, openIdx int) (int, bool) {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != '{' {
		return -1, false
	}
	const (
		stateCode = iota
		stateSingleQuote
		stateDoubleQuote
		stateTemplate
		stateLineComment
		stateBlockComment
	)
	state := stateCode
	depth := 0
	// 记录进入模板字符串 `${` 插值表达式时的外层花括号深度，闭合时回到模板字符串状态
	var tplExprDepths []int

	for i := openIdx; i < len(s); i++ {
		ch := s[i]
		switch state {
		case stateCode:
			switch ch {
			case '\'':
				state = stateSingleQuote
			case '"':
				state = stateDoubleQuote
			case '`':
				state = stateTemplate
			case '/':
				if i+1 < len(s) {
					if s[i+1] == '/' {
						state = stateLineComment
						i++
					} else if s[i+1] == '*' {
						state = stateBlockComment
						i++
					}
				}
			case '{':
				depth++
			case '}':
				depth--
				if len(tplExprDepths) > 0 && depth == tplExprDepths[len(tplExprDepths)-1] {
					tplExprDepths = tplExprDepths[:len(tplExprDepths)-1]
					state = stateTemplate
					continue
				}
				if depth == 0 {
					return i, true
				}
			}
		case stateSingleQuote:
			if ch == '\\' {
				i++
			} else if ch == '\'' {
				state = stateCode
			}
		case stateDoubleQuote:
			if ch == '\\' {
				i++
			} else if ch == '"' {
				state = stateCode
			}
		case stateTemplate:
			if ch == '\\' {
				i++
			} else if ch == '`' {
				state = stateCode
			} else if ch == '$' && i+1 < len(s) && s[i+1] == '{' {
				tplExprDepths = append(tplExprDepths, depth)
				depth++
				state = stateCode
				i++
			}
		case stateLineComment:
			if ch == '\n' || ch == '\r' {
				state = stateCode
			}
		case stateBlockComment:
			if ch == '*' && i+1 < len(s) && s[i+1] == '/' {
				state = stateCode
				i++
			}
		}
	}
	return -1, false
}

func (p *Proxy) handleWebIndexInject(w http.ResponseWriter, r *http.Request) {
	upURL := p.buildUpstreamURL(r.URL.Path, r.URL.RawQuery)
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upURL, nil)
	if err != nil {
		p.reverseProxy.ServeHTTP(w, r)
		return
	}
	copyRequestHeaders(upReq.Header, r.Header)
	upReq.Header.Del("Accept-Encoding")
	upReq.Header.Del("If-None-Match")
	upReq.Header.Del("If-Modified-Since")

	resp, err := p.httpClient.Do(upReq)
	if err != nil {
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	body, err := readMaybeGzipped(resp)
	if err != nil {
		http.Error(w, "read error", http.StatusBadGateway)
		return
	}

	htmlStr := string(body)
	if p.cfg.ModifyBaseHtmlPlayer {
		htmlStr = reDataAppVersion.ReplaceAllStringFunc(htmlStr, func(match string) string {
			sub := reDataAppVersion.FindStringSubmatch(match)
			if len(sub) != 4 || strings.Contains(sub[2], "-neowarp") {
				return match
			}
			return sub[1] + sub[2] + "-neowarp2" + sub[3]
		})
	}
	if p.cfg.ExternalPlayerURL != "" && ValidateExternalPlayerURL(p.cfg.ExternalPlayerURL) == nil {
		scriptTag := fmt.Sprintf(`<script defer src="%s"></script></body>`, html.EscapeString(p.cfg.ExternalPlayerURL))
		htmlStr = strings.Replace(htmlStr, "</body>", scriptTag, 1)
	}
	out := []byte(htmlStr)
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Del("Content-Encoding")
	if etag := strings.TrimSpace(w.Header().Get("ETag")); etag != "" {
		if strings.HasSuffix(etag, `"`) {
			w.Header().Set("ETag", strings.TrimSuffix(etag, `"`)+`-neowarp2"`)
		} else {
			w.Header().Set("ETag", etag+`-neowarp2`)
		}
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(out)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(out)
}

func isEdgeCORSCompatible(reqOrigin, cachedAllowOrigin string) bool {
	reqOrigin = strings.TrimSpace(reqOrigin)
	cachedAllowOrigin = strings.TrimSpace(cachedAllowOrigin)
	if reqOrigin == "" || cachedAllowOrigin == "" || cachedAllowOrigin == "*" {
		return true
	}
	return strings.EqualFold(reqOrigin, cachedAllowOrigin)
}

// edgeAuthScopeKey 为边缘缓存构造按认证主体隔离的命名空间前缀：
//   - 匿名请求使用 "anon" 分区，仅能命中上游明确允许匿名 200 返回的公开条目，绝不读取他人已鉴权缓存；
//   - 带 Emby Token 的请求使用 "tok:<sha256_prefix>" 分区，同一用户/播放器跨大小写路径、tag、PlaySessionId 或 header/query 方式 100% 命中缓存，
//     不同用户不同 Token 天然隔离，首次访问必须由上游 Emby 鉴权校验（200 才写入各自缓存分区，401/403 不缓存）。
func edgeAuthScopeKey(r *http.Request) string {
	tok := extractEmbyAuthToken(r)
	if tok == "" {
		return "anon"
	}
	sum := sha256.Sum256([]byte(tok))
	return "tok:" + hex.EncodeToString(sum[:16])
}

func responseForbidsEdgeStore(resp *http.Response) bool {
	if resp == nil {
		return true
	}
	cc := strings.ToLower(resp.Header.Get("Cache-Control"))
	return strings.Contains(cc, "no-store")
}

func (p *Proxy) handleCachedImage(w http.ResponseWriter, r *http.Request) {
	key := edgeAuthScopeKey(r) + "|" + NormalizedCacheKey(r.URL)
	if body, ct, etag, allowOrigin, vary, ok := p.imageCache.GetWithCORS(key); ok && isEdgeCORSCompatible(r.Header.Get("Origin"), allowOrigin) {
		p.metrics.imageCacheHits.Add(1)
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		if allowOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", allowOrigin)
		}
		if vary != "" {
			w.Header().Set("Vary", vary)
		}
		w.Header().Set("X-Neo-Warp-Edge-Cache", "HIT")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}

	upURL := p.buildUpstreamURL(r.URL.Path, r.URL.RawQuery)
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upURL, nil)
	if err != nil {
		http.Error(w, "upstream image error", http.StatusBadGateway)
		return
	}
	copyRequestHeaders(upReq.Header, r.Header)
	upReq.Header.Del("Accept-Encoding")
	resp, err := p.httpClient.Do(upReq)
	if err != nil {
		http.Error(w, "upstream image error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		p.revokeEmbyToken(extractEmbyAuthToken(r))
	}

	if resp.ContentLength > maxCachedImageBytes {
		http.Error(w, "upstream image exceeds maximum allowed size", http.StatusBadGateway)
		return
	}

	// BUG-243：使用 maxCachedImageBytes+1 探针检测超限，禁止静默截断返回 200 或缓存残片
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCachedImageBytes+1))
	if err != nil {
		http.Error(w, "image read error", http.StatusBadGateway)
		return
	}
	if int64(len(body)) > maxCachedImageBytes {
		http.Error(w, "upstream image exceeds maximum allowed size", http.StatusBadGateway)
		return
	}
	if resp.ContentLength > 0 && int64(len(body)) != resp.ContentLength {
		http.Error(w, "upstream image truncated", http.StatusBadGateway)
		return
	}
	if resp.StatusCode == http.StatusOK && len(body) > 0 && !responseForbidsEdgeStore(resp) {
		p.imageCache.SetWithCORS(
			key,
			body,
			resp.Header.Get("Content-Type"),
			resp.Header.Get("ETag"),
			resp.Header.Get("Access-Control-Allow-Origin"),
			resp.Header.Get("Vary"),
		)
	}
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("X-Neo-Warp-Edge-Cache", "MISS")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (p *Proxy) handleCachedSubtitle(w http.ResponseWriter, r *http.Request, format string) {
	ua := r.Header.Get("User-Agent")
	// 当客户端/格式允许安全 SRT->ASS 时纳入缓存键区分，避免污染不兼容客户端
	allowASS := p.cfg.EnableEmbySRTToASS && shouldConsiderSRTToASS(format, ua)
	key := edgeAuthScopeKey(r) + "|" + NormalizedCacheKey(r.URL)
	if allowASS {
		key += "|ass=1"
	}

	if body, ct, etag, allowOrigin, vary, ok := p.subtitleCache.GetWithCORS(key); ok && isEdgeCORSCompatible(r.Header.Get("Origin"), allowOrigin) {
		p.metrics.subtitleCacheHits.Add(1)
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		if allowOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", allowOrigin)
		}
		if vary != "" {
			w.Header().Set("Vary", vary)
		}
		w.Header().Set("X-Neo-Warp-Edge-Cache", "HIT")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}

	upURL := p.buildUpstreamURL(r.URL.Path, r.URL.RawQuery)
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upURL, nil)
	if err != nil {
		http.Error(w, "upstream subtitle error", http.StatusBadGateway)
		return
	}
	copyRequestHeaders(upReq.Header, r.Header)
	upReq.Header.Del("Accept-Encoding")
	if allowASS {
		upReq.Header.Del("If-None-Match")
		upReq.Header.Del("If-Modified-Since")
	}

	resp, err := p.httpClient.Do(upReq)
	if err != nil {
		http.Error(w, "upstream subtitle error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		p.revokeEmbyToken(extractEmbyAuthToken(r))
	}

	body, err := readMaybeGzipped(resp)
	if err != nil {
		http.Error(w, "subtitle read error", http.StatusBadGateway)
		return
	}

	ct := resp.Header.Get("Content-Type")
	outBody := body
	outETag := resp.Header.Get("ETag")
	if resp.StatusCode == http.StatusOK && allowASS {
		converted, didConvert := SafeConvertSRTToASS(body, p.cfg.ASSStyleHeader)
		if didConvert {
			outBody = converted
			ct = "text/x-ssa; charset=utf-8"
			outETag = appendETagSuffix(outETag, "-neowarp-ass")
			p.metrics.srtConvertedToASS.Add(1)
		} else {
			p.metrics.srtGuardSkipped.Add(1)
		}
	}

	if resp.StatusCode == http.StatusOK && len(outBody) > 0 && !responseForbidsEdgeStore(resp) {
		p.subtitleCache.SetWithCORS(
			key,
			outBody,
			ct,
			outETag,
			resp.Header.Get("Access-Control-Allow-Origin"),
			resp.Header.Get("Vary"),
		)
	}
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Del("Content-Encoding")
	if outETag != "" {
		w.Header().Set("ETag", outETag)
	}
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-Neo-Warp-Edge-Cache", "MISS")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(outBody)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(outBody)
}

func shouldConsiderSRTToASS(format, ua string) bool {
	f := strings.ToLower(strings.TrimSpace(format))
	// 严禁误伤 WebVTT / ASS / SSA / SUP / TTML
	if f != "srt" && f != "subrip" {
		return false
	}
	lua := strings.ToLower(ua)
	// Apple 原生 AVPlayer / Safari 对字幕 MIME/格式强校验时跳过转换
	if strings.Contains(lua, "applecoremedia") || strings.Contains(lua, "avplayer") {
		return false
	}
	return true
}

// SafeConvertSRTToASS 带严格格式安全护栏的 SRT -> ASS 样式转换：
// 仅在确认正文非 WebVTT / ASS / XML 且包含合法 SRT 时间轴行时才执行转换，杜绝破坏字幕。
func SafeConvertSRTToASS(raw []byte, assHeader string) ([]byte, bool) {
	cleaned := bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) // 去除 UTF-8 BOM
	trimmed := strings.TrimSpace(string(cleaned))
	if trimmed == "" {
		return raw, false
	}
	upperHead := strings.ToUpper(trimmed)
	if strings.HasPrefix(upperHead, "WEBVTT") ||
		strings.Contains(upperHead, "[SCRIPT INFO]") ||
		strings.HasPrefix(upperHead, "<?XML") ||
		strings.HasPrefix(upperHead, "<TT") {
		return raw, false
	}

	normalized := strings.ReplaceAll(trimmed, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	blocks := reBlankLineSplit.Split(normalized, -1)
	var events strings.Builder
	dialogueCount := 0

	for _, blk := range blocks {
		lines := strings.Split(strings.TrimSpace(blk), "\n")
		if len(lines) < 2 {
			continue
		}
		timeIdx := -1
		var m []string
		for i := 0; i < len(lines) && i <= 2; i++ {
			if match := reSRTTimeLine.FindStringSubmatch(strings.TrimSpace(lines[i])); len(match) == 9 {
				timeIdx = i
				m = match
				break
			}
		}
		if timeIdx < 0 || timeIdx+1 >= len(lines) {
			continue
		}
		startTS := formatASSTime(m[1], m[2], m[3], m[4])
		endTS := formatASSTime(m[5], m[6], m[7], m[8])
		textLines := lines[timeIdx+1:]
		convertedLines := make([]string, 0, len(textLines))
		for _, ln := range textLines {
			convertedLines = append(convertedLines, convertSRTTextLineToASS(ln))
		}
		text := strings.Join(convertedLines, `\N`)
		events.WriteString(fmt.Sprintf("Dialogue: 0,%s,%s,Default,,0,0,0,,%s\n", startTS, endTS, text))
		dialogueCount++
	}

	if dialogueCount == 0 {
		return raw, false
	}
	if assHeader == "" {
		assHeader = defaultASSHeader
	}
	return []byte(assHeader + events.String()), true
}

func appendETagSuffix(etag, suffix string) string {
	trimmed := strings.TrimSpace(etag)
	if trimmed == "" || suffix == "" {
		return trimmed
	}
	if strings.HasSuffix(trimmed, `"`) {
		return strings.TrimSuffix(trimmed, `"`) + suffix + `"`
	}
	return trimmed + suffix
}

func convertSRTTextLineToASS(line string) string {
	// 先转义文本中的字面花括号，避免与 ASS 控制标签冲突或被播放器误解析
	s := strings.ReplaceAll(line, "{", `\{`)
	s = strings.ReplaceAll(s, "}", `\}`)
	// 将常见样式标签转为 ASS override tag，其余 HTML 标签（如 <font>）直接剥除
	s = reSRTItalicOpen.ReplaceAllString(s, `{\i1}`)
	s = reSRTItalicClose.ReplaceAllString(s, `{\i0}`)
	s = reSRTBoldOpen.ReplaceAllString(s, `{\b1}`)
	s = reSRTBoldClose.ReplaceAllString(s, `{\b0}`)
	s = reSRTUnderOpen.ReplaceAllString(s, `{\u1}`)
	s = reSRTUnderClose.ReplaceAllString(s, `{\u0}`)
	s = reSRTHtmlTag.ReplaceAllString(s, "")
	return s
}

func formatASSTime(hh, mm, ss, ms string) string {
	// ASS 时间格式 H:MM:SS.cc（百分秒）
	h := strings.TrimLeft(hh, "0")
	if h == "" {
		h = "0"
	}
	cs := ms
	if len(cs) >= 2 {
		cs = cs[:2]
	}
	return h + ":" + mm + ":" + ss + "." + cs
}

// allowClient 执行客户端 UA / X-Emby-Client 黑白名单检查（未知模式 fail-closed 拒绝访问）。
func (p *Proxy) allowClient(r *http.Request) bool {
	switch p.cfg.ClientFilterMode {
	case "", ClientFilterOff:
		return true
	case ClientFilterBlacklist:
		if len(p.cfg.ClientFilterPatterns) == 0 {
			return true
		}
	case ClientFilterWhitelist:
		if len(p.cfg.ClientFilterPatterns) == 0 {
			return false
		}
	default:
		return false
	}
	haystack := strings.ToLower(r.Header.Get("User-Agent") + " " + r.Header.Get("X-Emby-Client") + " " + r.Header.Get("Authorization"))
	matched := false
	for _, pat := range p.cfg.ClientFilterPatterns {
		pat = strings.ToLower(strings.TrimSpace(pat))
		if pat != "" && strings.Contains(haystack, pat) {
			matched = true
			break
		}
	}
	if p.cfg.ClientFilterMode == ClientFilterBlacklist {
		return !matched
	}
	if p.cfg.ClientFilterMode == ClientFilterWhitelist {
		return matched
	}
	return false
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

// proxyWebSocket 通过 http.Hijacker 实现 /embywebsocket 与上游 Emby/Jellyfin 的全双工透明透传。
func (p *Proxy) proxyWebSocket(w http.ResponseWriter, r *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket hijack unsupported", http.StatusInternalServerError)
		return
	}

	host := p.upstreamURL.Hostname()
	port := p.upstreamURL.Port()
	if port == "" {
		if strings.EqualFold(p.upstreamURL.Scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	targetAddr := net.JoinHostPort(host, port)

	var upConn net.Conn
	var err error
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if strings.EqualFold(p.upstreamURL.Scheme, "https") {
		upConn, err = tls.DialWithDialer(dialer, "tcp", targetAddr, &tls.Config{
			ServerName:         p.upstreamURL.Hostname(),
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: p.cfg.UpstreamInsecureSkipVerify, //nolint:gosec // 仅在用户显式允许自签 HTTPS 上游时启用
		})
	} else {
		upConn, err = dialer.DialContext(r.Context(), "tcp", targetAddr)
	}
	if err != nil {
		http.Error(w, "upstream websocket dial failed", http.StatusBadGateway)
		return
	}
	defer upConn.Close()

	clientConn, clientRW, err := hj.Hijack()
	if err != nil {
		return
	}
	defer clientConn.Close()

	p.metrics.activeWebSockets.Add(1)
	defer p.metrics.activeWebSockets.Add(-1)

	outReq := r.Clone(context.Background())
	outReq.URL.Scheme = p.upstreamURL.Scheme
	outReq.URL.Host = p.upstreamURL.Host
	if p.upstreamURL.Path != "" && p.upstreamURL.Path != "/" {
		outReq.URL.Path = singleJoiningSlash(p.upstreamURL.Path, outReq.URL.Path)
	}
	outReq.Host = p.upstreamURL.Host
	outReq.RequestURI = ""
	if err := outReq.Write(upConn); err != nil {
		return
	}

	// 将 clientRW 缓冲中可能已读的字节先刷给上游
	if buffered := clientRW.Reader.Buffered(); buffered > 0 {
		buf := make([]byte, buffered)
		if n, _ := clientRW.Read(buf); n > 0 {
			_, _ = upConn.Write(buf[:n])
		}
	}

	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			_ = upConn.Close()
			_ = clientConn.Close()
		})
	}
	defer closeBoth()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer closeBoth()
		_, _ = io.Copy(upConn, clientConn)
	}()
	go func() {
		defer wg.Done()
		defer closeBoth()
		upReader := bufio.NewReader(upConn)
		_, _ = io.Copy(clientConn, upReader)
	}()
	wg.Wait()
}

func copyRequestHeaders(dst, src http.Header) {
	for k, vals := range src {
		if strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for k, vals := range src {
		lk := strings.ToLower(k)
		if lk == "content-length" || lk == "transfer-encoding" || lk == "connection" {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}
