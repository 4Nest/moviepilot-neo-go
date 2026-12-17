package main

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	pluginID           = "FeishuWebhook"
	pluginName         = "飞书 Webhook 机器人"
	pluginVersion      = "1.0.0"
	maxHistoryRecords  = 100
	maxRequestRecords  = 200
	secretMaskSentinel = "******"
)

var (
	// allowLoopbackWebhook 生产环境恒为 false；仅在 E2E 子进程测试使用 -tags feishuwebhook_e2e_loopback 编译时启用。
	allowLoopbackWebhook  = false
	reNumericLegacyHost   = regexp.MustCompile(`^(?:0[xX][0-9a-fA-F]+|0[0-7]*|[1-9][0-9]*)(?:\.(?:0[xX][0-9a-fA-F]+|0[0-7]*|[1-9][0-9]*))*$`)
	blockedFeishuPrefixes = []netip.Prefix{
		netip.MustParsePrefix("169.254.0.0/16"),     // AWS/GCP/Azure IMDS & IPv4 链路本地
		netip.MustParsePrefix("100.100.100.200/32"), // 阿里云元数据
		netip.MustParsePrefix("fd00:ec2::254/128"),  // AWS IMDSv2 IPv6
		netip.MustParsePrefix("fe80::/10"),          // IPv6 链路本地
	}
)

// Config 描述纯飞书 Webhook 插件的持久化配置（与内置 Telegram 通知渠道对齐）。
type Config struct {
	Enabled         bool        `json:"enabled"`
	WebBaseURL      string      `json:"web_base_url,omitempty"`
	TimeRange       string      `json:"time_range,omitempty"`    // 允许发送时段，如 "08:00-23:00"（对齐 MESSAGER_TIME_RANGE）
	InterceptWebSub bool        `json:"intercept_web_subscribe"` // 拦截 Web 普通用户求片并推飞书 Webhook 卡片提醒管理员审批
	DedupWindowSec  int         `json:"dedup_window_sec"`
	TimeoutSec      int         `json:"timeout_sec"`
	MaxRetries      int         `json:"max_retries"`
	Bots            []BotConfig `json:"bots"`
}

// BotConfig 描述单个飞书自定义群机器人 Webhook 与路由规则。
type BotConfig struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Enabled      bool     `json:"enabled"`
	WebhookURL   string   `json:"webhook_url"`
	Secret       string   `json:"secret,omitempty"`
	HasSecret    bool     `json:"has_secret,omitempty"`
	ClearSecret  bool     `json:"clear_secret,omitempty"`
	MsgFormat    string   `json:"msg_format"`    // interactive | post | text
	CardTemplate string   `json:"card_template"` // auto | blue | green | orange | red | purple | wathet | indigo
	Switches     []string `json:"switches"`      // 对齐内置通知场景开关：全部 | 资源下载 | 整理入库 | 订阅 | 站点 | 115风控 | 媒体服务器 | 系统 | 求片审批
	EventTypes   []string `json:"event_types"`   // 默认 notice.message；可选 all | notice.message | transfer.complete | download.added | subscribe.matched
	IncludeRegex string   `json:"include_regex,omitempty"`
	ExcludeRegex string   `json:"exclude_regex,omitempty"`
	AtAll        bool     `json:"at_all"`
	AtUserIDs    string   `json:"at_user_ids,omitempty"`
	KeywordHint  string   `json:"keyword_hint,omitempty"`
	ShowLinkBtn  bool     `json:"show_link_btn"`
	Remark       string   `json:"remark,omitempty"`
}

// DefaultConfig 返回安全的默认配置。
func DefaultConfig() Config {
	return Config{
		Enabled:         true,
		WebBaseURL:      "",
		TimeRange:       "",
		InterceptWebSub: false,
		DedupWindowSec:  8,
		TimeoutSec:      10,
		MaxRetries:      2,
		Bots:            []BotConfig{},
	}
}

func (c Config) Clone() Config {
	out := c
	out.Bots = make([]BotConfig, len(c.Bots))
	for i, b := range c.Bots {
		cp := b
		cp.Switches = append([]string(nil), b.Switches...)
		cp.EventTypes = append([]string(nil), b.EventTypes...)
		out.Bots[i] = cp
	}
	return out
}

// MaskedCopy 返回适合前端展示的脱敏配置副本（隐藏 secret 原文，保留 has_secret 标识）。
func (c Config) MaskedCopy() Config {
	out := c.Clone()
	for i := range out.Bots {
		if strings.TrimSpace(out.Bots[i].Secret) != "" {
			out.Bots[i].HasSecret = true
			out.Bots[i].Secret = ""
		} else {
			out.Bots[i].HasSecret = false
		}
	}
	return out
}

// NormalizeAndValidate 规范化配置并校验 Webhook URL、发送时段与正则合法性。
func NormalizeAndValidate(in Config, existing Config) (Config, error) {
	existingSecrets := make(map[string]string, len(existing.Bots))
	for _, b := range existing.Bots {
		if b.ID != "" && b.Secret != "" {
			existingSecrets[b.ID] = b.Secret
		}
	}

	out := in.Clone()
	out.WebBaseURL = strings.TrimRight(strings.TrimSpace(out.WebBaseURL), "/")
	if out.WebBaseURL != "" {
		u, err := url.Parse(out.WebBaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("MoviePilot 访问地址格式无效，请以 http:// 或 https:// 开头")
		}
	}
	out.TimeRange = strings.TrimSpace(out.TimeRange)
	if out.TimeRange != "" {
		if _, _, err := parseTimeRange(out.TimeRange); err != nil {
			return Config{}, fmt.Errorf("允许发送时段格式无效（示例 08:00-23:00）: %w", err)
		}
	}

	if out.DedupWindowSec < 0 {
		out.DedupWindowSec = 0
	}
	if out.DedupWindowSec > 300 {
		out.DedupWindowSec = 300
	}
	if out.TimeoutSec <= 0 {
		out.TimeoutSec = 10
	}
	if out.TimeoutSec > 30 {
		out.TimeoutSec = 30
	}
	if out.MaxRetries < 0 {
		out.MaxRetries = 0
	}
	if out.MaxRetries > 5 {
		out.MaxRetries = 5
	}

	seenIDs := make(map[string]bool, len(out.Bots))
	for i := range out.Bots {
		b := &out.Bots[i]
		b.ID = strings.TrimSpace(b.ID)
		if b.ID == "" {
			b.ID = fmt.Sprintf("feishu-bot-%d", i+1)
		}
		if seenIDs[b.ID] {
			return Config{}, fmt.Errorf("存在重复的机器人 ID: %s", b.ID)
		}
		seenIDs[b.ID] = true

		b.Name = strings.TrimSpace(b.Name)
		if b.Name == "" {
			b.Name = fmt.Sprintf("飞书机器人 #%d", i+1)
		}

		b.WebhookURL = strings.TrimSpace(b.WebhookURL)
		if err := validateWebhookURL(b.WebhookURL); err != nil {
			return Config{}, fmt.Errorf("机器人「%s」Webhook 地址无效: %w", b.Name, err)
		}

		rawSecret := strings.TrimSpace(b.Secret)
		switch {
		case b.ClearSecret:
			b.Secret = ""
		case rawSecret == secretMaskSentinel:
			oldSec, ok := existingSecrets[b.ID]
			if !ok {
				return Config{}, fmt.Errorf("机器人「%s」的加签密钥为脱敏占位符，修改 ID 或新增机器人时请重新填写完整密钥", b.Name)
			}
			b.Secret = oldSec
		case rawSecret == "" && b.HasSecret:
			b.Secret = existingSecrets[b.ID]
		default:
			b.Secret = rawSecret
		}
		b.ClearSecret = false
		b.HasSecret = b.Secret != ""

		switch strings.ToLower(strings.TrimSpace(b.MsgFormat)) {
		case "post", "text", "interactive":
			b.MsgFormat = strings.ToLower(strings.TrimSpace(b.MsgFormat))
		default:
			b.MsgFormat = "interactive"
		}

		switch strings.ToLower(strings.TrimSpace(b.CardTemplate)) {
		case "auto", "blue", "green", "orange", "red", "purple", "wathet", "indigo", "turquoise", "grey":
			b.CardTemplate = strings.ToLower(strings.TrimSpace(b.CardTemplate))
		default:
			b.CardTemplate = "auto"
		}

		b.Switches = normalizeSwitches(b.Switches)
		b.EventTypes = normalizeEventTypes(b.EventTypes)
		b.IncludeRegex = strings.TrimSpace(b.IncludeRegex)
		b.ExcludeRegex = strings.TrimSpace(b.ExcludeRegex)
		b.AtUserIDs = strings.TrimSpace(b.AtUserIDs)
		b.KeywordHint = strings.TrimSpace(b.KeywordHint)
		b.Remark = strings.TrimSpace(b.Remark)

		if b.IncludeRegex != "" {
			if _, err := regexp.Compile(b.IncludeRegex); err != nil {
				return Config{}, fmt.Errorf("机器人「%s」包含正则语法错误: %w", b.Name, err)
			}
		}
		if b.ExcludeRegex != "" {
			if _, err := regexp.Compile(b.ExcludeRegex); err != nil {
				return Config{}, fmt.Errorf("机器人「%s」排除正则语法错误: %w", b.Name, err)
			}
		}
	}
	return out, nil
}

func parseHHMM(s string) (int, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return 0, fmt.Errorf("应为 HH:MM")
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("时间超出 00:00~23:59 范围")
	}
	return h*60 + m, nil
}

func parseTimeRange(raw string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("格式应为 HH:MM-HH:MM")
	}
	startMin, err := parseHHMM(parts[0])
	if err != nil {
		return 0, 0, err
	}
	endMin, err := parseHHMM(parts[1])
	if err != nil {
		return 0, 0, err
	}
	return startMin, endMin, nil
}

func inAllowedTimeRange(raw string, now time.Time) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true
	}
	startMin, endMin, err := parseTimeRange(raw)
	if err != nil {
		return true
	}
	cur := now.Hour()*60 + now.Minute()
	if startMin <= endMin {
		return cur >= startMin && cur <= endMin
	}
	// 跨午夜时段，如 22:00-08:00
	return cur >= startMin || cur <= endMin
}

func isBlockedFeishuIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	a := addr.WithZone("").Unmap()
	if !allowLoopbackWebhook && a.IsLoopback() {
		return true
	}
	if a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() {
		return true
	}
	for _, pfx := range blockedFeishuPrefixes {
		if pfx.Contains(a) {
			return true
		}
	}
	return false
}

func validateWebhookURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("不能为空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("协议必须为 https 或 http")
	}
	if u.User != nil {
		return fmt.Errorf("URL 严禁嵌入用户名或密码凭据")
	}
	if u.Fragment != "" {
		return fmt.Errorf("URL 禁止包含锚点 (#)")
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("缺少主机名")
	}
	if portStr := strings.TrimSpace(u.Port()); portStr != "" {
		portNum, perr := strconv.Atoi(portStr)
		if perr != nil || portNum <= 0 || portNum > 65535 {
			return fmt.Errorf("端口无效: %q", portStr)
		}
	}
	lowHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if !allowLoopbackWebhook && (lowHost == "localhost" || strings.HasSuffix(lowHost, ".localhost")) {
		return fmt.Errorf("禁止使用本机回环域名作为 Webhook 地址: %q", host)
	}
	if lowHost == "metadata" || lowHost == "instance-data" || lowHost == "metadata.goog" || lowHost == "metadata.google.internal" || strings.HasSuffix(lowHost, ".internal") {
		return fmt.Errorf("禁止使用云元数据域名作为 Webhook 地址: %q", host)
	}
	if ipAddr, perr := netip.ParseAddr(host); perr == nil {
		if isBlockedFeishuIP(ipAddr) {
			return fmt.Errorf("禁止连接回环、链路本地、云元数据或未指定地址: %s", ipAddr.String())
		}
		return nil
	}
	// 拦截非标准整数/八进制/十六进制/缩略变形 IPv4（如 2130706433 / 0x7f000001 / 0177.0.0.1 / 127.1 / 0xa9fea9fe / 0）
	if reNumericLegacyHost.MatchString(lowHost) {
		return fmt.Errorf("禁止使用非标准数值 IP 作为 Webhook 主机: %q", host)
	}
	return nil
}

func normalizeSwitches(in []string) []string {
	if len(in) == 0 {
		return []string{"全部"}
	}
	allowed := map[string]bool{
		"全部":    true,
		"资源下载":  true,
		"整理入库":  true,
		"订阅":    true,
		"站点":    true,
		"115风控": true,
		"媒体服务器": true,
		"系统":    true,
		"求片审批":  true,
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		k := strings.TrimSpace(s)
		if !allowed[k] || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	if len(out) == 0 || seen["全部"] {
		return []string{"全部"}
	}
	return out
}

func normalizeEventTypes(in []string) []string {
	if len(in) == 0 {
		// 宿主已对入库（含整季聚合）、下载与订阅统一投递 notice.message；
		// 默认仅消费 notice.message，避免同时消费原始业务事件导致重复卡片或整季入库刷屏。
		return []string{"notice.message"}
	}
	allowed := map[string]bool{
		"all":               true,
		"notice.message":    true,
		"transfer.complete": true,
		"download.added":    true,
		"subscribe.matched": true,
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, ev := range in {
		k := strings.ToLower(strings.TrimSpace(ev))
		if !allowed[k] || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	if len(out) == 0 {
		return []string{"notice.message"}
	}
	if seen["all"] {
		return []string{"all"}
	}
	return out
}

func configFromMap(raw map[string]any) Config {
	def := DefaultConfig()
	if len(raw) == 0 {
		return def
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return def
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return def
	}
	norm, err := NormalizeAndValidate(cfg, cfg)
	if err != nil {
		if cfg.TimeoutSec <= 0 {
			cfg.TimeoutSec = def.TimeoutSec
		}
		if cfg.DedupWindowSec < 0 {
			cfg.DedupWindowSec = def.DedupWindowSec
		}
		return cfg
	}
	return norm
}

func configToMap(cfg Config) map[string]any {
	b, err := json.Marshal(cfg)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if out == nil {
		out = map[string]any{}
	}
	return out
}

type compiledBot struct {
	Bot            BotConfig
	IncludeRe      *regexp.Regexp
	ExcludeRe      *regexp.Regexp
	EventSet       map[string]bool
	AllowAllEv     bool
	SwitchSet      map[string]bool
	AllowAllSwitch bool
}

func compileBots(bots []BotConfig) []compiledBot {
	out := make([]compiledBot, 0, len(bots))
	for _, b := range bots {
		cb := compiledBot{
			Bot:       b,
			EventSet:  make(map[string]bool, len(b.EventTypes)),
			SwitchSet: make(map[string]bool, len(b.Switches)),
		}
		for _, ev := range b.EventTypes {
			if ev == "all" {
				cb.AllowAllEv = true
			}
			cb.EventSet[ev] = true
		}
		if len(b.EventTypes) == 0 {
			cb.EventSet["notice.message"] = true
		}
		for _, sw := range b.Switches {
			if sw == "全部" {
				cb.AllowAllSwitch = true
			}
			cb.SwitchSet[sw] = true
		}
		if len(b.Switches) == 0 {
			cb.AllowAllSwitch = true
		}
		if b.IncludeRegex != "" {
			cb.IncludeRe, _ = regexp.Compile(b.IncludeRegex)
		}
		if b.ExcludeRegex != "" {
			cb.ExcludeRe, _ = regexp.Compile(b.ExcludeRegex)
		}
		out = append(out, cb)
	}
	return out
}
