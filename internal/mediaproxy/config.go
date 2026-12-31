// Package mediaproxy 实现 MoviePilot-Neo-Go 内置 Neo-Warp Emby/Jellyfin 极致秒开 302 反代引擎。
// 硬边界：仅支持 Emby 与 Jellyfin，严禁支持 Plex 反代；本包位于 L2，仅依赖 L0/L1 窄接口。
package mediaproxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	ErrPlexProxyForbidden = errors.New("mediaproxy: 架构红线禁止对 Plex 启用 302 反代（Plex 仅支持精准局部刷新）")
	ErrInvalidUpstreamURL = errors.New("mediaproxy: 上游 Emby/Jellyfin 地址无效（仅允许 http/https 且必须包含主机名）")
	ErrInvalidListenAddr  = errors.New("mediaproxy: 监听地址格式无效")
	ErrInvalidNeoSig      = errors.New("mediaproxy: 无效或已过期的 neo_sig 直通令牌")
)

// IPBucketMode 控制直链缓存的 IP 分桶维度。
type IPBucketMode string

const (
	IPBucketServerEgress IPBucketMode = "server_egress" // 默认：同宿主机统一出口共享直链缓存
	IPBucketClientIP     IPBucketMode = "client_ip"     // 多出口/CDN 场景按客户端真实 IP 分桶
)

// ClientFilterMode 控制客户端 UA/X-Emby-Client 过滤模式。
type ClientFilterMode string

const (
	ClientFilterOff       ClientFilterMode = "off"
	ClientFilterBlacklist ClientFilterMode = "blacklist"
	ClientFilterWhitelist ClientFilterMode = "whitelist"
)

// InstanceConfig 描述一个独立的 Neo-Warp 反代监听实例（对应一台 Emby/Jellyfin/绿联媒体服务器）。
// 共享的秒开、预热、缓存与过滤等参数仍由外层 Config 提供。
type InstanceConfig struct {
	ID                         string `json:"id"`
	Name                       string `json:"name,omitempty"`
	Enabled                    *bool  `json:"enabled,omitempty"`
	ListenAddr                 string `json:"listen_addr"`
	ServerName                 string `json:"server_name"`
	ServerType                 string `json:"server_type"`
	UpstreamURL                string `json:"upstream_url"`
	UpstreamInsecureSkipVerify bool   `json:"upstream_insecure_skip_verify,omitempty"`
}

// IsEnabled 返回实例是否启用；省略 enabled 字段时默认启用。
func (i InstanceConfig) IsEnabled() bool {
	return i.Enabled == nil || *i.Enabled
}

// Config 定义 Neo-Warp 反代引擎的全部运行配置与 L0 窄接口依赖。
type Config struct {
	Enabled                    bool   `json:"enabled"`
	ListenAddr                 string `json:"listen_addr"`
	ServerName                 string `json:"server_name"`
	ServerType                 string `json:"server_type"` // 支持 "emby" | "jellyfin" | "ugreen"（严禁 "plex"）
	UpstreamURL                string `json:"upstream_url"`
	UpstreamInsecureSkipVerify bool   `json:"upstream_insecure_skip_verify,omitempty"` // 兼容绿联 9443 等局域网自签 HTTPS 上游
	DefaultStorage             string `json:"default_storage"`
	SigningSecret              string `json:"-"` // HMAC-SHA256 签发 neo_sig；严禁明文外泄

	// 起播加速核心开关
	BlockFFprobeOnHit       bool          `json:"block_ffprobe_on_hit"`
	DisableTranscodeForStrm bool          `json:"disable_transcode_for_strm"`
	HeadDirect302           bool          `json:"head_direct_302"` // true: HEAD 秒回 302；false: HEAD 秒回 200+精确 Content-Length
	IPBucketMode            IPBucketMode  `json:"ip_bucket_mode"`
	TrustedProxies          []string      `json:"trusted_proxies,omitempty"`
	LinkRefreshAhead        time.Duration `json:"link_refresh_ahead"`
	LinkFallbackTTL         time.Duration `json:"link_fallback_ttl"`
	NeoSigTTL               time.Duration `json:"neo_sig_ttl"`

	// 两级智能预热（详情页 T-3s + 片尾进度 T-180s）
	PrewarmOnDetail      bool `json:"prewarm_on_detail"`
	PrewarmOnProgress    bool `json:"prewarm_on_progress"`
	PrewarmLeadSeconds   int  `json:"prewarm_lead_seconds"`   // 默认 180s
	PrewarmEpisodesAhead int  `json:"prewarm_episodes_ahead"` // 默认 2（范围 1~2）
	PrewarmMaxPerMinute  int  `json:"prewarm_max_per_minute"` // 默认 30

	// Web 跨域补丁与外部播放器
	ModifyBaseHtmlPlayer bool   `json:"modify_base_html_player"`
	ExternalPlayerURL    string `json:"external_player_url,omitempty"`

	// 边缘缓存与 Emby 字幕样式增强
	ImageCacheTTL         time.Duration `json:"image_cache_ttl"`
	ImageCacheMaxBytes    int64         `json:"image_cache_max_bytes"`
	SubtitleCacheTTL      time.Duration `json:"subtitle_cache_ttl"`
	SubtitleCacheMaxBytes int64         `json:"subtitle_cache_max_bytes"`
	EnableEmbySRTToASS    bool          `json:"enable_emby_srt_to_ass"`
	ASSStyleHeader        string        `json:"ass_style_header,omitempty"`

	// 客户端 UA 过滤器
	ClientFilterMode     ClientFilterMode `json:"client_filter_mode"`
	ClientFilterPatterns []string         `json:"client_filter_patterns,omitempty"`

	// 路径投影（用于将 Emby 看到的 STRM 路径反推为 MediaRelPath）
	StrmRoots []string `json:"strm_roots,omitempty"`

	// Instances 为多实例反代配置；为空时兼容旧的单实例 listen_addr/upstream_url 字段。
	Instances []InstanceConfig `json:"instances,omitempty"`

	// L0 窄接口依赖注入（由 L4 cmd/mp-neo 装配，严禁直接导入兄弟 L2 包）
	CloudResolver domain.CloudLinkResolver `json:"-"`
	StrmStore     domain.StrmMetaStore     `json:"-"`
	MediaReader   domain.MediaServerReader `json:"-"`
	Logger        *slog.Logger             `json:"-"`

	// PlayHealHook 为可选的播放期 STRM 死链自愈回调（由 L4 注入 PlayHealth.Heal，严禁导入 internal/strm 保持 L2 隔离）。
	PlayHealHook func(ctx context.Context, rec *domain.StrmRecord) (*domain.StrmRecord, error) `json:"-"`

	// StreamHTTPClientProvider / StreamAuthRetryHook / StreamAuthRetryHookEx 供服务端零缓冲代理流模式（如 Google Drive ProxyStream）
	// 注入代理网络客户端与 401/403 透明重试钩子（Ex 额外透传触发失败的 Authorization 头防并发 403 误杀健康 SA，GD-17）。
	StreamHTTPClientProvider func(ctx context.Context, storageSlug string) (*http.Client, error)                   `json:"-"`
	StreamAuthRetryHook      func(ctx context.Context, storageSlug string, statusCode int) bool                    `json:"-"`
	StreamAuthRetryHookEx    func(ctx context.Context, storageSlug string, statusCode int, failedAuth string) bool `json:"-"`
}

// ValidateListenAddr 严格校验 TCP 监听地址格式（host:port 或 :port，allowZeroPort 允许测试用 :0 随机端口）。
func ValidateListenAddr(addr string, allowZeroPort bool) error {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return fmt.Errorf("%w: 监听地址不能为空", ErrInvalidListenAddr)
	}
	host, portStr, err := net.SplitHostPort(trimmed)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidListenAddr, err)
	}
	if strings.ContainsAny(host, " \t\r\n/") {
		return fmt.Errorf("%w: 主机名包含非法字符", ErrInvalidListenAddr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 || (!allowZeroPort && port == 0) {
		return fmt.Errorf("%w: 端口 %q 超出有效范围 (1..65535)", ErrInvalidListenAddr, portStr)
	}
	return nil
}

// ValidateUpstreamURL 严格校验上游媒体服务器 URL（必须为 http 或 https 且 Host 非空）。
func ValidateUpstreamURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, ErrInvalidUpstreamURL
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil {
		return nil, ErrInvalidUpstreamURL
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(u.Host) == "" || strings.TrimSpace(u.Hostname()) == "" {
		return nil, ErrInvalidUpstreamURL
	}
	return u, nil
}

// EffectiveInstances 返回规范化后的反代实例列表：
// - 显式配置了 instances 时按其返回（补齐 id/name/server_type/server_name 缺省值）；
// - 未配置 instances 时，将旧的单实例 listen_addr/upstream_url 包装为 default 实例。
func (c Config) EffectiveInstances() []InstanceConfig {
	if len(c.Instances) > 0 {
		out := make([]InstanceConfig, len(c.Instances))
		for i, inst := range c.Instances {
			out[i] = inst
			if strings.TrimSpace(out[i].ID) == "" {
				out[i].ID = fmt.Sprintf("warp-%d", i+1)
			}
			if strings.TrimSpace(out[i].ServerType) == "" {
				out[i].ServerType = strings.TrimSpace(c.ServerType)
			}
			if strings.TrimSpace(out[i].ServerType) == "" {
				out[i].ServerType = "emby"
			}
			if strings.TrimSpace(out[i].Name) == "" {
				if strings.TrimSpace(out[i].ServerName) != "" {
					out[i].Name = strings.TrimSpace(out[i].ServerName)
				} else {
					out[i].Name = out[i].ID
				}
			}
		}
		return out
	}
	if strings.TrimSpace(c.ListenAddr) == "" && strings.TrimSpace(c.UpstreamURL) == "" {
		return nil
	}
	enabled := true
	name := strings.TrimSpace(c.ServerName)
	if name == "" {
		name = "默认"
	}
	return []InstanceConfig{{
		ID:                         "default",
		Name:                       name,
		Enabled:                    &enabled,
		ListenAddr:                 strings.TrimSpace(c.ListenAddr),
		ServerName:                 strings.TrimSpace(c.ServerName),
		ServerType:                 strings.TrimSpace(c.ServerType),
		UpstreamURL:                strings.TrimSpace(c.UpstreamURL),
		UpstreamInsecureSkipVerify: c.UpstreamInsecureSkipVerify,
	}}
}

// ForInstance 将共享 Config 与单个实例字段合并成可直接构建 Proxy 的单实例 Config。
func (c Config) ForInstance(inst InstanceConfig) Config {
	out := c
	out.Instances = nil
	out.Enabled = inst.IsEnabled()
	out.ListenAddr = inst.ListenAddr
	out.ServerName = inst.ServerName
	if strings.TrimSpace(inst.ServerType) != "" {
		out.ServerType = inst.ServerType
	}
	out.UpstreamURL = inst.UpstreamURL
	out.UpstreamInsecureSkipVerify = inst.UpstreamInsecureSkipVerify
	return out
}

// ValidateConfig 校验 Neo-Warp 配置合法性；requireEndpoints 为 true 时强制要求 listen_addr 与 upstream_url 非空。
func ValidateConfig(cfg Config, requireEndpoints bool, allowZeroPort bool) error {
	st := strings.ToLower(strings.TrimSpace(cfg.ServerType))
	if st == "plex" {
		return ErrPlexProxyForbidden
	}
	if st != "" && st != "emby" && st != "jellyfin" && st != "ugreen" {
		return fmt.Errorf("mediaproxy: 不支持的媒体服务器类型 %q（支持 emby / jellyfin / ugreen）", cfg.ServerType)
	}
	if err := ValidateExternalPlayerURL(cfg.ExternalPlayerURL); err != nil {
		return err
	}
	if ipMode := IPBucketMode(strings.ToLower(strings.TrimSpace(string(cfg.IPBucketMode)))); ipMode != "" {
		switch ipMode {
		case IPBucketServerEgress, IPBucketClientIP:
		default:
			return fmt.Errorf("mediaproxy: 无效的 IP 分桶模式 %q（仅支持 server_egress / client_ip）", cfg.IPBucketMode)
		}
	}
	if mode := ClientFilterMode(strings.ToLower(strings.TrimSpace(string(cfg.ClientFilterMode)))); mode != "" {
		switch mode {
		case ClientFilterOff, ClientFilterBlacklist, ClientFilterWhitelist:
		default:
			return fmt.Errorf("mediaproxy: 无效的客户端过滤模式 %q（仅支持 off / blacklist / whitelist）", cfg.ClientFilterMode)
		}
	}

	if len(cfg.Instances) > 0 {
		instances := cfg.EffectiveInstances()
		seenIDs := make(map[string]struct{}, len(instances))
		seenEndpoints := make(map[string]struct{}, len(instances))
		seenServerNames := make(map[string]struct{}, len(instances))
		enabledCount := 0
		for _, inst := range instances {
			id := strings.TrimSpace(inst.ID)
			if id == "" {
				return fmt.Errorf("mediaproxy: 反代实例缺少 id")
			}
			if _, dup := seenIDs[id]; dup {
				return fmt.Errorf("mediaproxy: 反代实例 id 重复: %s", id)
			}
			seenIDs[id] = struct{}{}
			instType := strings.ToLower(strings.TrimSpace(inst.ServerType))
			if instType == "plex" {
				return ErrPlexProxyForbidden
			}
			if instType != "" && instType != "emby" && instType != "jellyfin" && instType != "ugreen" {
				return fmt.Errorf("mediaproxy: 实例 %s 不支持的媒体服务器类型 %q（支持 emby / jellyfin / ugreen）", id, inst.ServerType)
			}
			if !inst.IsEnabled() {
				if strings.TrimSpace(inst.ListenAddr) != "" {
					if err := ValidateListenAddr(inst.ListenAddr, allowZeroPort); err != nil {
						return fmt.Errorf("mediaproxy: 实例 %s listen_addr 无效: %w", id, err)
					}
				}
				if strings.TrimSpace(inst.UpstreamURL) != "" {
					if _, err := ValidateUpstreamURL(inst.UpstreamURL); err != nil {
						return fmt.Errorf("mediaproxy: 实例 %s upstream_url 无效: %w", id, err)
					}
				}
				continue
			}
			enabledCount++
			if requireEndpoints && strings.TrimSpace(inst.ListenAddr) == "" {
				return fmt.Errorf("mediaproxy: 实例 %s 缺少 listen_addr", id)
			}
			if requireEndpoints && strings.TrimSpace(inst.UpstreamURL) == "" {
				return fmt.Errorf("mediaproxy: 实例 %s 缺少 upstream_url", id)
			}
			if strings.TrimSpace(inst.ListenAddr) != "" || requireEndpoints {
				if err := ValidateListenAddr(inst.ListenAddr, allowZeroPort); err != nil {
					return fmt.Errorf("mediaproxy: 实例 %s listen_addr 无效: %w", id, err)
				}
			}
			if strings.TrimSpace(inst.UpstreamURL) != "" || requireEndpoints {
				if _, err := ValidateUpstreamURL(inst.UpstreamURL); err != nil {
					return fmt.Errorf("mediaproxy: 实例 %s upstream_url 无效: %w", id, err)
				}
			}
			endpointKey := strings.ToLower(strings.TrimSpace(inst.ListenAddr))
			if endpointKey != "" {
				if _, dup := seenEndpoints[endpointKey]; dup {
					return fmt.Errorf("mediaproxy: 反代实例监听地址重复: %s", inst.ListenAddr)
				}
				seenEndpoints[endpointKey] = struct{}{}
			}
			serverName := strings.ToLower(strings.TrimSpace(inst.ServerName))
			if serverName != "" {
				if _, dup := seenServerNames[serverName]; dup {
					return fmt.Errorf("mediaproxy: 反代实例 server_name 重复: %s", inst.ServerName)
				}
				seenServerNames[serverName] = struct{}{}
			}
		}
		if requireEndpoints && enabledCount == 0 {
			return fmt.Errorf("mediaproxy: 至少需要启用一个反代实例")
		}
		if enabledCount > 1 {
			for _, inst := range instances {
				if inst.IsEnabled() && strings.TrimSpace(inst.ServerName) == "" {
					return fmt.Errorf("mediaproxy: 多实例模式下实例 %s 必须填写 server_name", inst.ID)
				}
			}
		}
		return nil
	}

	if strings.TrimSpace(cfg.ListenAddr) != "" || requireEndpoints {
		if err := ValidateListenAddr(cfg.ListenAddr, allowZeroPort); err != nil {
			return err
		}
	}
	if strings.TrimSpace(cfg.UpstreamURL) != "" || requireEndpoints {
		if _, err := ValidateUpstreamURL(cfg.UpstreamURL); err != nil {
			return err
		}
	}
	return nil
}

// SanitizeUpstreamURL 剥离上游 URL 中的 userinfo（用户名/密码）与敏感查询参数，防止 status/metrics/日志泄露凭据。
func SanitizeUpstreamURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil {
		// 降级兜底：若无法解析但含 userinfo 标记，剥离 scheme://...@ 凭据段
		if idx := strings.Index(trimmed, "://"); idx >= 0 {
			rest := trimmed[idx+3:]
			if at := strings.Index(rest, "@"); at >= 0 {
				return trimmed[:idx+3] + rest[at+1:]
			}
		}
		return trimmed
	}
	u.User = nil
	if u.RawQuery != "" {
		q := u.Query()
		changed := false
		for k := range q {
			if isSensitiveUpstreamQueryKey(k) {
				q.Del(k)
				changed = true
			}
		}
		if changed {
			u.RawQuery = q.Encode()
		}
	}
	return u.String()
}

func isSensitiveUpstreamQueryKey(key string) bool {
	norm := strings.ToLower(strings.TrimSpace(key))
	norm = strings.NewReplacer("-", "", "_", "").Replace(norm)
	for _, token := range []string{
		"apikey", "token", "password", "passwd", "pwd", "secret",
		"auth", "signature", "sig", "cookie", "session", "key",
	} {
		if norm == token || strings.Contains(norm, token) {
			return true
		}
	}
	return false
}

// ValidateExternalPlayerURL 校验外部播放器脚本注入 URL：仅允许空值、http/https 或单斜杠安全相对路径，严禁引号/尖括号/反斜杠/控制字符形成 HTML 属性注入与存储型 XSS。
func ValidateExternalPlayerURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '\t' || r == '"' || r == '\'' || r == '<' || r == '>' || r == '\\' {
			return fmt.Errorf("mediaproxy: external_player_url 包含非法字符")
		}
	}
	if strings.HasPrefix(trimmed, "/") {
		if strings.HasPrefix(trimmed, "//") {
			return fmt.Errorf("mediaproxy: external_player_url 不允许使用协议相对路径 //")
		}
		return nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("mediaproxy: external_player_url 格式无效: %w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return fmt.Errorf("mediaproxy: external_player_url 仅允许 http/https URL 或站内相对路径")
	}
	return nil
}

func (c *Config) validateAndApplyDefaults() (*url.URL, []*net.IPNet, error) {
	st := strings.ToLower(strings.TrimSpace(c.ServerType))
	if st == "plex" {
		return nil, nil, ErrPlexProxyForbidden
	}
	if st == "" {
		st = "emby"
	}
	if st != "emby" && st != "jellyfin" && st != "ugreen" {
		return nil, nil, fmt.Errorf("mediaproxy: 不支持的媒体服务器类型 %q（支持 emby / jellyfin / ugreen）", c.ServerType)
	}
	c.ServerType = st

	u, err := ValidateUpstreamURL(c.UpstreamURL)
	if err != nil {
		return nil, nil, err
	}

	if c.DefaultStorage == "" {
		c.DefaultStorage = "u115"
	}
	if c.SigningSecret == "" {
		buf := make([]byte, 32)
		_, _ = rand.Read(buf)
		c.SigningSecret = hex.EncodeToString(buf)
	}
	c.IPBucketMode = IPBucketMode(strings.ToLower(strings.TrimSpace(string(c.IPBucketMode))))
	if c.IPBucketMode == "" {
		c.IPBucketMode = IPBucketServerEgress
	}
	switch c.IPBucketMode {
	case IPBucketServerEgress, IPBucketClientIP:
	default:
		return nil, nil, fmt.Errorf("mediaproxy: 无效的 IP 分桶模式 %q（仅支持 server_egress / client_ip）", c.IPBucketMode)
	}
	if c.LinkRefreshAhead <= 0 {
		c.LinkRefreshAhead = 120 * time.Second
	}
	if c.LinkFallbackTTL <= 0 {
		c.LinkFallbackTTL = 10 * time.Minute
	}
	if c.NeoSigTTL <= 0 {
		c.NeoSigTTL = 6 * time.Hour
	}
	if c.PrewarmLeadSeconds <= 0 {
		c.PrewarmLeadSeconds = 180
	}
	if c.PrewarmEpisodesAhead <= 0 {
		c.PrewarmEpisodesAhead = 2
	}
	if c.PrewarmEpisodesAhead > 2 {
		c.PrewarmEpisodesAhead = 2
	}
	if c.PrewarmMaxPerMinute <= 0 {
		c.PrewarmMaxPerMinute = 30
	}
	if c.ImageCacheTTL <= 0 {
		c.ImageCacheTTL = 24 * time.Hour
	}
	if c.ImageCacheMaxBytes <= 0 {
		c.ImageCacheMaxBytes = cache.EffectiveMemoryBudget(128*1024*1024, 0.125, 16*1024*1024)
	}
	if c.SubtitleCacheTTL <= 0 {
		c.SubtitleCacheTTL = 2 * time.Hour
	}
	if c.SubtitleCacheMaxBytes <= 0 {
		c.SubtitleCacheMaxBytes = cache.EffectiveMemoryBudget(32*1024*1024, 0.042, 4*1024*1024)
	}
	c.ExternalPlayerURL = strings.TrimSpace(c.ExternalPlayerURL)
	if err := ValidateExternalPlayerURL(c.ExternalPlayerURL); err != nil {
		return nil, nil, err
	}
	c.ClientFilterMode = ClientFilterMode(strings.ToLower(strings.TrimSpace(string(c.ClientFilterMode))))
	if c.ClientFilterMode == "" {
		c.ClientFilterMode = ClientFilterOff
	}
	switch c.ClientFilterMode {
	case ClientFilterOff, ClientFilterBlacklist, ClientFilterWhitelist:
	default:
		return nil, nil, fmt.Errorf("mediaproxy: 无效的客户端过滤模式 %q（仅支持 off / blacklist / whitelist）", c.ClientFilterMode)
	}
	if c.ASSStyleHeader == "" {
		c.ASSStyleHeader = defaultASSHeader
	}

	var trusted []*net.IPNet
	for _, raw := range c.TrustedProxies {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.Contains(raw, "/") {
			if _, ipnet, err := net.ParseCIDR(raw); err == nil {
				trusted = append(trusted, ipnet)
			}
		} else if ip := net.ParseIP(raw); ip != nil {
			maskBits := 32
			if ip.To4() == nil {
				maskBits = 128
			}
			trusted = append(trusted, &net.IPNet{IP: ip, Mask: net.CIDRMask(maskBits, maskBits)})
		}
	}
	return u, trusted, nil
}

// MetricsSnapshot 汇总 Neo-Warp 实时运行与压测指标（供仪表盘 /cloud & /mediaproxy 展示）。
type MetricsSnapshot struct {
	Redirect302Total     int64   `json:"redirect_302_total"`
	CacheHits            int64   `json:"cache_hits"`
	CacheMisses          int64   `json:"cache_misses"`
	CacheHitRate         float64 `json:"cache_hit_rate"`
	SingleflightCoalesce int64   `json:"singleflight_coalesced"`
	HeadFastHandled      int64   `json:"head_fast_handled"`
	FFprobeBlocked       int64   `json:"ffprobe_blocked"`
	MediaStreamsInjected int64   `json:"media_streams_injected"`
	NeoSigFastPath       int64   `json:"neo_sig_fast_path"`
	PrewarmDetailCount   int64   `json:"prewarm_detail_count"`
	PrewarmProgressCount int64   `json:"prewarm_progress_count"`
	ImageCacheHits       int64   `json:"image_cache_hits"`
	SubtitleCacheHits    int64   `json:"subtitle_cache_hits"`
	SRTConvertedToASS    int64   `json:"srt_converted_to_ass"`
	SRTGuardSkipped      int64   `json:"srt_guard_skipped"`
	ActiveWebSockets     int64   `json:"active_websockets"`
	AvgRedirectLatencyUs float64 `json:"avg_redirect_latency_us"`
}

type metricsCollector struct {
	redirect302Total     atomic.Int64
	redirectLatencyUsSum atomic.Int64
	cacheHits            atomic.Int64
	cacheMisses          atomic.Int64
	singleflightCoalesce atomic.Int64
	headFastHandled      atomic.Int64
	ffprobeBlocked       atomic.Int64
	mediaStreamsInjected atomic.Int64
	neoSigFastPath       atomic.Int64
	prewarmDetailCount   atomic.Int64
	prewarmProgressCount atomic.Int64
	imageCacheHits       atomic.Int64
	subtitleCacheHits    atomic.Int64
	srtConvertedToASS    atomic.Int64
	srtGuardSkipped      atomic.Int64
	activeWebSockets     atomic.Int64
}

func (m *metricsCollector) snapshot() MetricsSnapshot {
	tot := m.redirect302Total.Load()
	hits := m.cacheHits.Load()
	misses := m.cacheMisses.Load()
	var hitRate float64
	if hits+misses > 0 {
		hitRate = float64(hits) / float64(hits+misses)
	}
	var avgUs float64
	if tot > 0 {
		avgUs = float64(m.redirectLatencyUsSum.Load()) / float64(tot)
	}
	return MetricsSnapshot{
		Redirect302Total:     tot,
		CacheHits:            hits,
		CacheMisses:          misses,
		CacheHitRate:         hitRate,
		SingleflightCoalesce: m.singleflightCoalesce.Load(),
		HeadFastHandled:      m.headFastHandled.Load(),
		FFprobeBlocked:       m.ffprobeBlocked.Load(),
		MediaStreamsInjected: m.mediaStreamsInjected.Load(),
		NeoSigFastPath:       m.neoSigFastPath.Load(),
		PrewarmDetailCount:   m.prewarmDetailCount.Load(),
		PrewarmProgressCount: m.prewarmProgressCount.Load(),
		ImageCacheHits:       m.imageCacheHits.Load(),
		SubtitleCacheHits:    m.subtitleCacheHits.Load(),
		SRTConvertedToASS:    m.srtConvertedToASS.Load(),
		SRTGuardSkipped:      m.srtGuardSkipped.Load(),
		ActiveWebSockets:     m.activeWebSockets.Load(),
		AvgRedirectLatencyUs: avgUs,
	}
}
