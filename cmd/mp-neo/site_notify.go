package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

const (
	defaultSiteMessageIntervalMinutes = 30
	defaultSiteAlertCooldownMinutes   = 60
	maxSiteMessagesInSummaryBody      = 5
)

// siteNotificationPolicy 表示从 SiteNetwork 系统配置解析出的站点健康告警与站内信巡检策略。
type siteNotificationPolicy struct {
	SentinelFailThreshold   int
	SentinelCooldownMinutes int // 基础熔断冷却时长（分钟，阶梯退避 1x->2x->4x 最高 60m）
	HealthAlertEnabled      bool
	SiteMessageEnabled      bool
	SiteMessageInterval     int // 单位：分钟（5~1440）
	AlertCooldownMinutes    int // 同站同类异常告警最小静默窗口（分钟）
}

func defaultSiteNotificationPolicy() siteNotificationPolicy {
	return siteNotificationPolicy{
		SentinelFailThreshold:   indexer.DefaultCircuitThreshold,
		SentinelCooldownMinutes: int(indexer.DefaultSiteCircuitBaseCooldown.Minutes()),
		HealthAlertEnabled:      true,
		SiteMessageEnabled:      true,
		SiteMessageInterval:     defaultSiteMessageIntervalMinutes,
		AlertCooldownMinutes:    defaultSiteAlertCooldownMinutes,
	}
}

func loadSiteNotificationPolicy(ctx context.Context, database *db.DB, cfgMgr *config.Manager) siteNotificationPolicy {
	p := defaultSiteNotificationPolicy()
	if database != nil {
		if raw, ok, err := database.GetConfig(ctx, "SiteNetwork"); err == nil && ok && raw != nil {
			if m, isMap := raw.(map[string]any); isMap {
				if n, ok2 := parseFlexPositiveInt(m["sentinel_fail_threshold"]); ok2 {
					if n > 20 {
						n = 20
					}
					p.SentinelFailThreshold = n
				}
				if n, ok2 := parseFlexPositiveInt(m["sentinel_cooldown_minutes"]); ok2 {
					if n > 180 {
						n = 180
					}
					p.SentinelCooldownMinutes = n
				}
				if v, has := m["site_health_alert_enabled"]; has {
					if b, ok2 := parseFlexBool(v); ok2 {
						p.HealthAlertEnabled = b
					}
				}
				if v, has := m["site_message_enabled"]; has {
					if b, ok2 := parseFlexBool(v); ok2 {
						p.SiteMessageEnabled = b
					}
				}
				if n, ok2 := parseFlexPositiveInt(m["site_message_interval"]); ok2 {
					if n < 5 {
						n = 5
					}
					if n > 1440 {
						n = 1440
					}
					p.SiteMessageInterval = n
				}
				if n, ok2 := parseFlexPositiveInt(m["site_alert_cooldown_minutes"]); ok2 {
					if n < 5 {
						n = 5
					}
					if n > 1440 {
						n = 1440
					}
					p.AlertCooldownMinutes = n
				}
			}
		}
	}
	if cfgMgr != nil {
		if raw, ok := cfgMgr.GetRuntimeEnv(ctx, "SITE_MESSAGE_INTERVAL"); ok && raw != nil {
			if n, ok2 := parseFlexPositiveInt(raw); ok2 {
				if n < 5 {
					n = 5
				}
				if n > 1440 {
					n = 1440
				}
				p.SiteMessageInterval = n
			}
		}
	}
	return p
}

func parseFlexPositiveInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, x > 0
	case int64:
		return int(x), x > 0
	case float64:
		n := int(x)
		return n, n > 0
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil && n > 0
	default:
		return 0, false
	}
}

// resolveFlareSolverrClient 按 SiteNetwork 配置与环境变量装配可选外置 FlareSolverr 客户端。
// 仅当显式配置了非空 endpoint 时返回已启用客户端，供 render=true 站点在遭遇 Cloudflare 质询时调用。
func resolveFlareSolverrClient(ctx context.Context, database *db.DB, cfgMgr *config.Manager) *indexer.FlareSolverrClient {
	var endpoint string
	timeoutMs := 60000

	parseTimeout := func(raw any) {
		if n, ok := parseFlexPositiveInt(raw); ok {
			if n <= 300 {
				timeoutMs = n * 1000
			} else {
				timeoutMs = n
			}
		}
	}

	if database != nil {
		if raw, ok, err := database.GetConfig(ctx, "SiteNetwork"); err == nil && ok && raw != nil {
			if m, isMap := raw.(map[string]any); isMap {
				for _, k := range []string{"flaresolverr_url", "flaresolverr_endpoint"} {
					if v, has := m[k]; has && v != nil {
						if s := strings.TrimSpace(fmt.Sprint(v)); s != "" && s != "<nil>" {
							endpoint = s
							break
						}
					}
				}
				if v, has := m["flaresolverr_timeout"]; has && v != nil {
					parseTimeout(v)
				}
			}
		}
	}
	if endpoint == "" && cfgMgr != nil {
		for _, k := range []string{"FLARESOLVERR_URL", "FLARESOLVERR_ENDPOINT"} {
			if raw, ok := cfgMgr.GetRuntimeEnv(ctx, k); ok && raw != nil {
				if s := strings.TrimSpace(fmt.Sprint(raw)); s != "" && s != "<nil>" {
					endpoint = s
					break
				}
			}
		}
		if raw, ok := cfgMgr.GetRuntimeEnv(ctx, "FLARESOLVERR_TIMEOUT"); ok && raw != nil {
			parseTimeout(raw)
		}
	}
	if endpoint == "" {
		for _, k := range []string{"FLARESOLVERR_URL", "FLARESOLVERR_ENDPOINT"} {
			if s := strings.TrimSpace(os.Getenv(k)); s != "" {
				endpoint = s
				break
			}
		}
		if s := strings.TrimSpace(os.Getenv("FLARESOLVERR_TIMEOUT")); s != "" {
			parseTimeout(s)
		}
	}
	if endpoint == "" {
		return nil
	}
	return indexer.NewFlareSolverrClient(endpoint, timeoutMs, nil)
}

// applySiteNetworkConfig 将 SiteNetwork 策略同步至站点健康哨兵与站内信巡检定时任务（启动与热重载共用）。
func applySiteNetworkConfig(
	ctx context.Context,
	database *db.DB,
	cfgMgr *config.Manager,
	sentinel *indexer.SiteHealthSentinel,
	sched *scheduler.Scheduler,
) {
	policy := loadSiteNotificationPolicy(ctx, database, cfgMgr)
	if sentinel != nil {
		cooldown := time.Duration(policy.SentinelCooldownMinutes) * time.Minute
		if cooldown < time.Minute {
			cooldown = indexer.DefaultSiteCircuitBaseCooldown
		}
		sentinel.Configure(true, policy.SentinelFailThreshold, cooldown)
	}
	if sched != nil {
		var trig scheduler.Trigger
		if policy.SiteMessageEnabled {
			if t, err := scheduler.NewIntervalTrigger(time.Duration(policy.SiteMessageInterval)*time.Minute, 0); err == nil {
				trig = t
			}
		}
		if trig != nil && api.LoadDisabledSchedulerJobs(ctx, database)[scheduler.JobSiteMessageCheck] {
			sched.UpdateJobPausedTrigger(scheduler.JobSiteMessageCheck, trig)
		} else {
			sched.UpdateJobTrigger(scheduler.JobSiteMessageCheck, trig)
		}
	}
}

type siteAlertKind string

const (
	siteAlertKindAuth      siteAlertKind = "auth"
	siteAlertKindRateLimit siteAlertKind = "ratelimit"
	siteAlertKindConnect   siteAlertKind = "connect"
)

type siteAlertRecord struct {
	kind      siteAlertKind
	sentAt    time.Time
	recovered bool
}

// siteAlertCooldownTracker 控制单站异常告警防轰炸冷却与恢复通知闭环：
// - 同站同类异常在冷却窗口内只发 1 次；
// - 若从普通连接/限流异常升级为凭据失效（auth），立即放行高优告警；
// - 仅对实际发出过异常告警的站点，在后续恢复时发送 1 次恢复通知。
type siteAlertCooldownTracker struct {
	mu      sync.Mutex
	records map[string]siteAlertRecord
	nowFunc func() time.Time
}

func newSiteAlertCooldownTracker() *siteAlertCooldownTracker {
	return &siteAlertCooldownTracker{
		records: make(map[string]siteAlertRecord),
		nowFunc: time.Now,
	}
}

func (t *siteAlertCooldownTracker) AllowAlert(domainKey string, kind siteAlertKind, cooldown time.Duration) bool {
	norm := indexer.NormalizeDomain(domainKey)
	if norm == "" {
		return false
	}
	if cooldown <= 0 {
		cooldown = time.Duration(defaultSiteAlertCooldownMinutes) * time.Minute
	}
	now := t.nowFunc()
	t.mu.Lock()
	defer t.mu.Unlock()
	prev, exists := t.records[norm]
	if exists {
		escalatedToAuth := kind == siteAlertKindAuth && prev.kind != siteAlertKindAuth
		if !escalatedToAuth && now.Sub(prev.sentAt) < cooldown {
			return false
		}
	}
	t.records[norm] = siteAlertRecord{kind: kind, sentAt: now, recovered: false}
	return true
}

func (t *siteAlertCooldownTracker) ConsumeRecovered(domainKey string) bool {
	norm := indexer.NormalizeDomain(domainKey)
	if norm == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, exists := t.records[norm]
	if !exists || rec.recovered {
		return false
	}
	// 仅标记已发过恢复通知，保留 sentAt 告警静默时间戳，防止抖动站点「熔断 -> 恢复 -> 几分钟后再熔断」乒乓刷屏
	rec.recovered = true
	t.records[norm] = rec
	return true
}

type siteAlertMeta struct {
	Name          string
	Domain        string
	URL           string
	Active        bool
	SentinelAlert bool
	Found         bool
}

func resolveSiteMetaForAlert(ctx context.Context, database *db.DB, domainRaw string) siteAlertMeta {
	norm := indexer.NormalizeDomain(domainRaw)
	meta := siteAlertMeta{
		Name:          norm,
		Domain:        norm,
		Active:        true,
		SentinelAlert: true,
	}
	if database == nil || norm == "" {
		return meta
	}
	rows, err := database.ListSites(ctx)
	if err != nil {
		return meta
	}
	for _, row := range rows {
		rowDom := indexer.NormalizeDomain(firstNonEmptyString(row.Domain, row.URL))
		rowURLDom := indexer.NormalizeDomain(row.URL)
		if rowDom != norm && rowURLDom != norm {
			continue
		}
		meta.Found = true
		meta.Active = row.IsActive
		if strings.TrimSpace(row.Name) != "" {
			meta.Name = strings.TrimSpace(row.Name)
		}
		meta.URL = indexer.SanitizeSiteURL(row.URL)
		if row.Note != nil {
			if raw, has := row.Note["sentinel_alert"]; has {
				if b, ok := parseFlexBool(raw); ok {
					meta.SentinelAlert = b
				}
			}
		}
		break
	}
	return meta
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func classifySiteAlertKind(authFailed bool, reason string) siteAlertKind {
	if authFailed {
		return siteAlertKindAuth
	}
	lower := strings.ToLower(strings.TrimSpace(reason))
	for _, kw := range []string{"429", "限流", "rate_limit", "rate limit", "ratelimit", "too many", "cloudflare", "人机", "风控", "质询", "captcha"} {
		if strings.Contains(lower, kw) {
			return siteAlertKindRateLimit
		}
	}
	return siteAlertKindConnect
}

// bindSiteNotificationEvents 绑定站点站内信推送与站点异常/恢复/认证降级告警通知，统一归入 MType="站点"。
func bindSiteNotificationEvents(bus *eventbus.Bus, database *db.DB, notifier *notify.Dispatcher) func() {
	if bus == nil || notifier == nil {
		return func() {}
	}
	tracker := newSiteAlertCooldownTracker()

	unsubs := []func(){
		bus.Subscribe(domain.EventSiteMessageReceived, func(ctx context.Context, ev domain.Event) {
			policy := loadSiteNotificationPolicy(ctx, database, nil)
			if !policy.SiteMessageEnabled {
				return
			}
			payload, ok := extractSiteMessageEventPayload(ev.Payload)
			if !ok || len(payload.Messages) == 0 {
				return
			}
			msg := buildSiteMessageNotification(payload)
			if strings.TrimSpace(msg.Title) == "" {
				return
			}
			_ = notifier.Enqueue(msg)
		}),
		bus.Subscribe(domain.EventSiteHealthTripped, func(ctx context.Context, ev domain.Event) {
			m, ok := ev.Payload.(map[string]any)
			if !ok || m == nil {
				return
			}
			dom := indexer.NormalizeDomain(firstMapString(m, "domain", "site"))
			if dom == "" {
				return
			}
			policy := loadSiteNotificationPolicy(ctx, database, nil)
			if !policy.HealthAlertEnabled {
				return
			}
			meta := resolveSiteMetaForAlert(ctx, database, dom)
			if meta.Found && (!meta.Active || !meta.SentinelAlert) {
				return
			}
			authFailed, _ := parseFlexBool(m["auth_failed"])
			reason := indexer.SanitizeSiteAlertText(firstMapString(m, "reason", "error"))
			kind := classifySiteAlertKind(authFailed, reason)
			cooldown := time.Duration(policy.AlertCooldownMinutes) * time.Minute
			if !tracker.AllowAlert(dom, kind, cooldown) {
				return
			}
			fails, _ := parseFlexPositiveInt(m["consecutive_fails"])
			cooldownMin, _ := parseFlexPositiveInt(m["cooldown_minutes"])
			var untilPtr *time.Time
			switch u := m["circuit_until"].(type) {
			case *time.Time:
				untilPtr = u
			case time.Time:
				if !u.IsZero() {
					cp := u
					untilPtr = &cp
				}
			}
			msg := buildSiteHealthTrippedNotification(meta, kind, reason, fails, cooldownMin, untilPtr)
			_ = notifier.Enqueue(msg)
		}),
		bus.Subscribe(domain.EventSiteHealthRecovered, func(ctx context.Context, ev domain.Event) {
			m, ok := ev.Payload.(map[string]any)
			if !ok || m == nil {
				return
			}
			dom := indexer.NormalizeDomain(firstMapString(m, "domain", "site"))
			if dom == "" {
				return
			}
			if !tracker.ConsumeRecovered(dom) {
				return
			}
			policy := loadSiteNotificationPolicy(ctx, database, nil)
			if !policy.HealthAlertEnabled {
				return
			}
			meta := resolveSiteMetaForAlert(ctx, database, dom)
			if meta.Found && (!meta.Active || !meta.SentinelAlert) {
				return
			}
			_ = notifier.Enqueue(buildSiteHealthRecoveredNotification(meta))
		}),
		bus.Subscribe(domain.EventSiteAuthChanged, func(ctx context.Context, ev domain.Event) {
			m, ok := ev.Payload.(map[string]any)
			if !ok || m == nil {
				return
			}
			level, hasLevel := parseSiteFlexInt(m["auth_level"])
			if !hasLevel || level >= 2 {
				return
			}
			policy := loadSiteNotificationPolicy(ctx, database, nil)
			if !policy.HealthAlertEnabled {
				return
			}
			siteKey := firstMapString(m, "site", "domain")
			if siteKey == "" {
				siteKey = "站点认证"
			}
			if !tracker.AllowAlert("siteauth:"+siteKey, siteAlertKindAuth, time.Duration(policy.AlertCooldownMinutes)*time.Minute) {
				return
			}
			diagCode := firstMapString(m, "diag_code")
			reason := indexer.SanitizeSiteAlertText(firstMapString(m, "message", "reason"))
			_ = notifier.Enqueue(buildSiteAuthDegradedNotification(siteKey, diagCode, reason))
		}),
	}

	return func() {
		for _, fn := range unsubs {
			if fn != nil {
				fn()
			}
		}
	}
}

func parseSiteFlexInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	default:
		return 0, false
	}
}

func extractSiteMessageEventPayload(raw any) (chain.SiteMessageEventPayload, bool) {
	switch p := raw.(type) {
	case chain.SiteMessageEventPayload:
		return p, true
	case *chain.SiteMessageEventPayload:
		if p != nil {
			return *p, true
		}
	}
	return chain.SiteMessageEventPayload{}, false
}

func buildSiteMessageNotification(p chain.SiteMessageEventPayload) domain.NotificationMessage {
	siteLabel := firstNonEmptyString(p.SiteName, p.Domain, "站点")
	if len(p.Messages) == 1 {
		m := p.Messages[0]
		lines := make([]string, 0, 5)
		lines = append(lines, "站点："+siteLabel)
		lines = append(lines, "标题："+firstNonEmptyString(m.Title, "新站内信"))
		if s := strings.TrimSpace(m.Sender); s != "" {
			lines = append(lines, "发件人："+s)
		}
		if t := strings.TrimSpace(m.Time); t != "" {
			lines = append(lines, "时间："+t)
		}
		if body := strings.TrimSpace(m.Content); body != "" {
			lines = append(lines, "内容："+body)
		}
		link := indexer.SanitizeSiteURL(firstNonEmptyString(m.URL, p.InboxURL))
		return domain.NotificationMessage{
			MType: "站点",
			Title: fmt.Sprintf("📩 站点站内信：%s", siteLabel),
			Text:  strings.Join(lines, "\n"),
			Link:  link,
		}
	}

	// 同站多条未读站内信自动合并，防刷屏
	lines := make([]string, 0, maxSiteMessagesInSummaryBody*2+3)
	lines = append(lines, fmt.Sprintf("站点：%s（新增 %d 条未读）", siteLabel, len(p.Messages)))
	shown := len(p.Messages)
	if shown > maxSiteMessagesInSummaryBody {
		shown = maxSiteMessagesInSummaryBody
	}
	for i := 0; i < shown; i++ {
		m := p.Messages[i]
		head := fmt.Sprintf("%d. %s", i+1, firstNonEmptyString(m.Title, "新站内信"))
		if t := strings.TrimSpace(m.Time); t != "" {
			head += fmt.Sprintf("（%s）", t)
		}
		lines = append(lines, head)
		if body := strings.TrimSpace(m.Content); body != "" {
			rs := []rune(body)
			if len(rs) > 120 {
				body = strings.TrimSpace(string(rs[:120])) + "…"
			}
			lines = append(lines, "   "+strings.ReplaceAll(body, "\n", " "))
		}
	}
	if rest := len(p.Messages) - shown; rest > 0 {
		lines = append(lines, fmt.Sprintf("其余 %d 条请前往站点收件箱查看", rest))
	}
	return domain.NotificationMessage{
		MType: "站点",
		Title: fmt.Sprintf("📩 站点站内信：%s（新增 %d 条）", siteLabel, len(p.Messages)),
		Text:  strings.Join(lines, "\n"),
		Link:  indexer.SanitizeSiteURL(p.InboxURL),
	}
}

func buildSiteHealthTrippedNotification(
	meta siteAlertMeta,
	kind siteAlertKind,
	reason string,
	fails int,
	cooldownMin int,
	until *time.Time,
) domain.NotificationMessage {
	siteLabel := firstNonEmptyString(meta.Name, meta.Domain, "未知站点")
	var (
		title     string
		typeLabel string
		advice    string
	)
	switch kind {
	case siteAlertKindAuth:
		title = fmt.Sprintf("🔐 站点凭据失效：%s", siteLabel)
		typeLabel = "Cookie / 鉴权失效（已立即熔断止损）"
		advice = "请更新站点 Cookie、触发 CookieCloud 同步或检查 API Key"
	case siteAlertKindRateLimit:
		title = fmt.Sprintf("⚠️ 站点限流/风控熔断：%s", siteLabel)
		typeLabel = "限流 / 风控质询"
		advice = "已暂停请求避险，可检查站点流控或错峰定时任务"
	default:
		title = fmt.Sprintf("⚠️ 站点连接异常熔断：%s", siteLabel)
		typeLabel = "连接失败 / 服务异常"
		advice = "请检查站点域名可达性、代理配置或站点维护状态"
	}

	siteLine := siteLabel
	if meta.Domain != "" && !strings.EqualFold(meta.Name, meta.Domain) {
		siteLine = fmt.Sprintf("%s（%s）", siteLabel, meta.Domain)
	}
	lines := []string{
		"站点：" + siteLine,
		"类型：" + typeLabel,
	}
	if fails > 0 {
		lines = append(lines, fmt.Sprintf("失败次数：连续 %d 次", fails))
	}
	cleanReason := strings.Join(strings.Fields(strings.TrimSpace(reason)), " ")
	if rs := []rune(cleanReason); len(rs) > 180 {
		cleanReason = strings.TrimSpace(string(rs[:180])) + "…"
	}
	if cleanReason != "" {
		lines = append(lines, "原因："+cleanReason)
	}
	if until != nil && !until.IsZero() {
		lines = append(lines, fmt.Sprintf("冷却恢复：%s 后自动试探", until.In(time.Local).Format("15:04")))
	} else if cooldownMin > 0 {
		lines = append(lines, fmt.Sprintf("冷却时长：%d 分钟", cooldownMin))
	}
	lines = append(lines, "建议："+advice)

	return domain.NotificationMessage{
		MType: "站点",
		Title: title,
		Text:  strings.Join(lines, "\n"),
		Link:  indexer.SanitizeSiteURL(meta.URL),
	}
}

func buildSiteHealthRecoveredNotification(meta siteAlertMeta) domain.NotificationMessage {
	siteLabel := firstNonEmptyString(meta.Name, meta.Domain, "未知站点")
	siteLine := siteLabel
	if meta.Domain != "" && !strings.EqualFold(meta.Name, meta.Domain) {
		siteLine = fmt.Sprintf("%s（%s）", siteLabel, meta.Domain)
	}
	lines := []string{
		"站点：" + siteLine,
		"状态：健康熔断已自动解除，已恢复参与搜索与订阅",
	}
	return domain.NotificationMessage{
		MType: "站点",
		Title: fmt.Sprintf("✅ 站点恢复正常：%s", siteLabel),
		Text:  strings.Join(lines, "\n"),
		Link:  indexer.SanitizeSiteURL(meta.URL),
	}
}

func buildSiteAuthDegradedNotification(siteKey, diagCode, reason string) domain.NotificationMessage {
	lines := []string{
		"认证站点：" + siteKey,
	}
	if diagCode != "" {
		lines = append(lines, "诊断码："+diagCode)
	}
	if reason != "" {
		lines = append(lines, "原因："+reason)
	}
	lines = append(lines, "建议：请前往设置中心检查站点认证凭据并重新验证")
	return domain.NotificationMessage{
		MType: "站点",
		Title: fmt.Sprintf("🔐 站点用户认证降级：%s", siteKey),
		Text:  strings.Join(lines, "\n"),
	}
}
